package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// newsShow is a seasonShow whose episodes can be had from Usenet: uploads has the postings
// by their GUID, named "height id".
type newsShow struct {
	*seasonShow
	*news
}

func newNewsShow(t *testing.T, uploads map[string]upload) *newsShow {
	w := &newsShow{seasonShow: newSeasonShow(t, 6, 6)}
	w.account.Items = nil
	w.news = byGUID(t, &w.Sources, uploads)
	w.Offered = func(_ context.Context, title *core.Title, as core.KeepAsker, rel core.Release) ([]core.Release, error) {
		if as.Profile != "HD" || rel.Protocol != core.ProtocolUsenet || rel.GUID == "" || rel.NZBURL != "https://news.invalid/"+rel.GUID {
			t.Errorf("offered %+v for %s", rel, as)
		}
		rel.Info = releaseparse.Parse(rel.Name)
		return []core.Release{rel}, nil
	}
	return w
}

// byGUID is usenet with an indexer that knows a posting by its GUID, whatever episode it is
// listed for.
func byGUID(t *testing.T, s *Sources, uploads map[string]upload) *news {
	n := usenet(t, s, uploads)
	posting := func(r core.Release) core.Release {
		r.ID = r.GUID
		return r
	}
	s.Usenet.Names = func(r core.Release) (string, []string) { return r.IndexerID, []string{r.GUID} }
	stored, all, fetch, layout := s.Usenet.Stored, s.Usenet.StoredAll, s.Usenet.Fetch, s.Usenet.Layout
	s.Usenet.StoredAll = func(ctx context.Context, rows []core.Release) ([]bool, error) {
		rows = slices.Clone(rows)
		for i := range rows {
			rows[i] = posting(rows[i])
		}
		return all(ctx, rows)
	}
	s.Usenet.Stored = func(ctx context.Context, r core.Release) (vault.Key, error) { return stored(ctx, posting(r)) }
	s.Usenet.Fetch = func(ctx context.Context, r core.Release) (vault.Key, error) { return fetch(ctx, posting(r)) }
	s.Usenet.Layout = func(ctx context.Context, rec *vault.Record, r core.Release, file string, yield func() bool) (*vault.Layout, string, error) {
		return layout(ctx, rec, posting(r), file, yield)
	}
	return n
}

// nzbPick is the NZB called "height id" for an episode, as the season's list has it.
func nzbPick(ep int, name string) keep.Pick {
	height, id, _ := strings.Cut(name, " ")
	target, _ := json.Marshal(core.ReleaseTarget{Season: 1, Episode: ep, PackID: id})
	return keep.Pick{Version: 1, Protocol: keep.UsenetProtocol, Source: "news", Release: fmt.Sprint(id, "@", ep), Target: string(target),
		Name: fmt.Sprintf("Signal.S01E%02d.%sp.WEB.H264-GRP", ep, height), Size: 9, GUID: id, Link: "https://news.invalid/" + id}
}

// giveNZBs gives an episode the season's job for these.
func (w *newsShow) giveNZBs(ep int, names ...string) keep.Job {
	w.t.Helper()
	p := nzbPick(ep, names[0])
	for _, name := range names[1:] {
		p.More = append(p.More, nzbPick(ep, name))
	}
	j := must(w.Store.AddJob(w.t.Context(), keep.Job{KeepID: w.of(ep).ID, Kind: keep.JobAdd}))
	must(dbOf(w.Store).ExecContext(w.t.Context(), `UPDATE keep_jobs SET kind=?,resume_release=? WHERE id=?`, keep.JobSeason, p.Encode(), j.ID))
	return must(w.Store.Job(w.t.Context(), j.ID))
}

// A season's download is one that nobody waits for, also if the pass reads the accounts anew
// as its job begins.
func TestSeasonNZBPaysAsNobody(t *testing.T) {
	w := newNewsShow(t, map[string]upload{"a": {}})
	asked, fetch := 0, w.Usenet.Fetch
	w.Usenet.Fetch = func(ctx context.Context, r core.Release) (vault.Key, error) {
		if asked++; !core.KeepGrabFrom(ctx).Unattended() {
			t.Error("a person pays")
		}
		return fetch(ctx, r)
	}
	p := w.Sources.newPass()
	p.accounts = []debrid.KeepInventory{{Current: func() bool { return false }}}
	if r := p.Run(t.Context(), leaseJob(t, w.Sources, w.giveNZBs(2, "1080 a"))); asked != 1 || r.Err != nil {
		t.Errorf("%d downloads, %+v", asked, r)
	}
}

func (w *seasonShow) at(now time.Time) {
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
}

// A season's job tries its NZBs as a film's job does, asks no indexer for another list and
// no account, and says one of three things: done, none of these, or when to come back.
func TestSeasonJobNZBs(t *testing.T) {
	refused := func(end core.KeepFetchEnd) upload {
		return upload{refuse: fetchError{sent: end != core.KeepFetchDay, end: end}}
	}
	morning := executionTime.Add(10 * time.Hour)
	full := upload{refuse: fetchError{end: core.KeepFetchDay, until: morning}}
	contradicts := upload{verdict: core.CopyUnclear, why: core.ErrCopyProviderContradicts}
	for _, tc := range []struct {
		name    string
		uploads map[string]upload
		setup   func(w *newsShow)
		// The season knew that nobody can prove them, and has no other.
		unproven bool
		want     string // status, outcome and the release that it has
		fetched  string
		tried    string
		end      keep.SeasonEnd
		until    time.Time
	}{
		{name: "the first is good", want: "done  a", fetched: "a", tried: "a matched"},
		{name: "refused", uploads: map[string]upload{"a": refused(core.KeepFetchRefused)}, want: "done  b", fetched: "a b", tried: "a no-nzb, b matched"},
		{name: "cut short", uploads: map[string]upload{"a": refused(core.KeepFetchUnclear)}, want: "done  b", fetched: "a b", tried: "a unclear, b matched"},
		{name: "articles are gone", uploads: map[string]upload{"a": {verdict: core.CopyMissing}}, want: "done  b", fetched: "a b", tried: "a articles-missing, b matched"},
		{name: "it has another episode", uploads: map[string]upload{"a": {files: "Signal.S01E05.mkv"}}, want: "done  b", fetched: "a b", tried: "a wrong-file, b matched"},
		{name: "another show's file with that number", uploads: map[string]upload{"a": {files: "Tall.Tale.S01E02.mkv Signal.S01E01.mkv"}}, want: "done  b", fetched: "a b", tried: "a wrong-file, b matched"},
		{name: "none is any good", uploads: map[string]upload{"a": refused(core.KeepFetchRefused), "b": {verdict: core.CopyMissing}, "c": {layout: keep.NZBNotMedia}},
			want: "failed no-release ", fetched: "a b c", tried: "a no-nzb, b articles-missing, c not-media", end: keep.EndEpisode},
		{name: "a provider contradicts itself", uploads: map[string]upload{"a": contradicts}, want: "done  b", fetched: "a b", tried: "a unproven, b matched"},
		{name: "it does so for all", uploads: map[string]upload{"a": contradicts, "b": contradicts, "c": contradicts}, want: "failed no-release ", fetched: "a b c", tried: "a unproven, b unproven, c unproven", end: keep.EndEpisode},
		{name: "it does so, and the season has nothing else", unproven: true, uploads: map[string]upload{"a": contradicts}, want: "done  a", fetched: "a", tried: "a matched"},
		{name: "the day's share is spent", uploads: map[string]upload{"a": full, "b": full}, want: "failed no-release ", fetched: "a b", tried: "a held, b held", end: keep.EndAccount, until: morning},
		{name: "one round said nothing", uploads: map[string]upload{"a": {layout: "?"}, "b": {verdict: core.CopyMissing}}, setup: func(w *newsShow) {
			layout := w.Usenet.Layout
			w.Usenet.Layout = func(ctx context.Context, rec *vault.Record, r core.Release, file string, yield func() bool) (*vault.Layout, string, error) {
				if r.GUID == "a" {
					return nil, "", errors.New("slow")
				}
				return layout(ctx, rec, r, file, yield)
			}
		}, want: "failed no-release ", fetched: "a b", tried: "a held, b articles-missing", end: keep.EndAccount, until: executionTime.Add(keep.NZBAgain)},
		{name: "somebody plays", setup: func(w *newsShow) { w.playing = true }, want: "waiting waiting ", fetched: "a"},
		{name: "none fits any more", setup: func(w *newsShow) {
			w.Offered = func(context.Context, *core.Title, core.KeepAsker, core.Release) ([]core.Release, error) {
				return nil, nil
			}
		}, want: "failed no-release ", end: keep.EndEpisode},
		{name: "no provider any more", setup: func(w *newsShow) { w.set = "" }, want: "waiting waiting "},
		{name: "beside an older server", setup: func(w *newsShow) {
			w.Usenet.SeasonsKnown = func(context.Context) (bool, error) { return false, nil }
		}, want: "waiting waiting "},
		{name: "an older server comes before the download", setup: func(w *newsShow) {
			asked := 0
			w.Usenet.SeasonsKnown = func(context.Context) (bool, error) { asked++; return asked%2 == 1, nil }
		}, want: "waiting waiting ", fetched: "a"},
		{name: "its episode is not out", setup: func(w *newsShow) {
			w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
				title := epTitle(key)
				title.Released = executionTime.AddDate(1, 0, 0)
				return title, nil
			}
		}, want: "failed no-release "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newNewsShow(t, tc.uploads)
			if tc.setup != nil {
				tc.setup(w)
			}
			j := w.giveNZBs(2, "1080 a", "1080 b", "720 c")
			picks := j.NZBs()
			if tc.unproven {
				for i := range picks {
					picks[i].Unproven = true
				}
				p := picks[0]
				p.More = picks[1:]
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET resume_release=? WHERE id=?`, p.Encode(), j.ID))
				j = must(w.Store.Job(t.Context(), j.ID))
			}
			j = follow(t, w.Sources, j)
			has := strings.TrimSuffix(bound(t, w.Sources, j), "@2")
			if got := fmt.Sprint(j.Status, " ", j.Outcome, " ", has); got != tc.want {
				t.Fatalf("%q, attempts %+v; want %q", got, j.Attempts, tc.want)
			}
			if got := strings.Join(w.fetched, " "); got != tc.fetched {
				t.Errorf("fetched %q, want %q", got, tc.fetched)
			}
			if got := strings.ReplaceAll(tried(j), "@2", ""); got != tc.tried {
				t.Errorf("tried %q, want %q", got, tc.tried)
			}
			if end, until := j.SeasonEnd(); end != tc.end || !until.Equal(tc.until) {
				t.Errorf("about %q until %s", end, until)
			}
			if !reflect.DeepEqual(j.NZBs(), picks) {
				t.Errorf("its NZBs are %+v", j.NZBs())
			}
			if len(w.asked) != 0 || w.lists != 0 {
				t.Errorf("an account was asked: %v, read %d times", w.asked, w.lists)
			}
		})
	}
}

// What was blocked for the episode, or pinned, during a step is not bound at its end.
func TestSeasonNZBBlockedMeanwhile(t *testing.T) {
	w := newNewsShow(t, nil)
	barred := ""
	w.Bars = func(_ core.RatingKey, r core.Release) bool { return r.GUID == barred }
	j := leaseJob(t, w.Sources, w.giveNZBs(2, "1080 a", "1080 b"))
	r := w.NewPass().Run(t.Context(), j)
	if r.Publish == nil {
		t.Fatalf("%+v", r)
	}
	defer r.Release()
	barred = "a"
	if err := r.Publish(t.Context(), w.Store, j); !errors.Is(err, keep.ErrStale) || bound(t, w.Sources, j) != "" {
		t.Errorf("published: %v", err)
	}
	barred = "b"
	if err := r.Publish(t.Context(), w.Store, j); err != nil {
		t.Errorf("blocked by a rule for another one: %v", err)
	}
}

// A season's job that waits for a play has asked the indexer once, and goes on with what it
// has saved.
func TestSeasonNZBAfterAPlay(t *testing.T) {
	w := newNewsShow(t, nil)
	w.playing = true
	j := follow(t, w.Sources, w.giveNZBs(2, "1080 a", "1080 b"))
	if j.Status != keep.JobParked || !j.WaitUntil.Before(executionTime.Add(15*time.Minute)) || w.checked != 0 {
		t.Fatalf("%+v, %d checks", j, w.checked)
	}
	w.playing = false
	w.at(j.WaitUntil)
	if j = follow(t, w.Sources, j); j.Status != keep.JobDone || strings.Join(w.fetched, " ") != "a" || w.binding(j).FilePath != epFile(2) {
		t.Errorf("%+v, fetched %v", j, w.fetched)
	}
}

// An episode whose show gets nothing by itself any more, or that a person took over, is not
// downloaded, also when that is so only right before the request would leave.
func TestSeasonNZBStoppedBeforeItLeaves(t *testing.T) {
	for name, change := range map[string]string{
		"automatic off": `UPDATE keep_titles SET monitor='{"seasons":"all","auto":false}' WHERE scope='show'`,
		"stopped":       `UPDATE keep_reasons SET reason='left' WHERE keep_id=(SELECT id FROM keep_titles WHERE scope='show')`,
		"taken over":    `UPDATE keep_jobs SET owner_node='another' WHERE kind='season'`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newNewsShow(t, nil)
			fetch := w.Usenet.Fetch
			w.Usenet.Fetch = func(ctx context.Context, r core.Release) (vault.Key, error) {
				must(dbOf(w.Store).ExecContext(ctx, change))
				return fetch(ctx, r)
			}
			j := leaseJob(t, w.Sources, w.giveNZBs(2, "1080 a", "1080 b"))
			r := w.NewPass().Run(t.Context(), j)
			var grabs int
			check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_grabs`).Scan(&grabs))
			if !errors.Is(r.Err, keep.ErrStale) || grabs != 0 || len(w.fetched) != 1 {
				t.Errorf("%v, %d downloads left, %v", r.Err, grabs, w.fetched)
			}
		})
	}
}

// newsTurning is a turning in a home that saves NZBs too. lists has what a search finds for
// an episode, "nzb:pack:2 web:1": the release, its GUID for an NZB, and its step.
type newsTurning struct {
	*turning
	*news
	lists func(ep int) string
}

func newNewsTurning(t *testing.T, episodes int, uploads map[string]upload, lists func(ep int) string) *newsTurning {
	w := &newsTurning{turning: newTurning(t, episodes, episodes), lists: lists}
	add := w.Add
	w.news = byGUID(t, &w.Sources, uploads)
	w.Add = add
	w.seasons.NZBs = func() string { return w.set }
	w.found = func(ep int) (rows []core.Release, steps []int) {
		for one := range strings.FieldsSeq(w.lists(ep)) {
			name, rank, _ := strings.Cut(one, "=")
			var step int
			fmt.Sscan(rank, &step)
			guid, nzb := strings.CutPrefix(name, "nzb:")
			pack := strings.HasPrefix(guid, "pack")
			r := packFor(ep, "")
			r.Name, r.Info = "Signal.S01.1080p.WEB.H264-GRP", core.ReleaseInfo{Seasons: []int{1}, FullSeason: true}
			if r.Target = (&core.ReleaseTarget{Season: 1, Episode: ep, PackID: guid}); !pack {
				r.Name, r.Info = fmt.Sprintf("Signal.S01E%02d.1080p.WEB.H264-GRP", ep), core.ReleaseInfo{Seasons: []int{1}, Episodes: []int{ep}}
			}
			if r.ID = guid; nzb {
				r.Protocol, r.IndexerID, r.Private = core.ProtocolUsenet, "news", true
				r.GUID, r.NZBURL = guid, "https://news.invalid/"+guid+"?apikey=secret"
			} else {
				r.InfoHash = strings.ReplaceAll(fmt.Sprintf("%40s", fmt.Sprintf("%x", guid)), " ", "0")
			}
			rows, steps = append(rows, r), append(steps, step)
		}
		return rows, steps
	}
	w.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, rel core.Release) ([]core.Release, error) {
		if strings.Contains(rel.NZBURL, "secret") {
			t.Errorf("the key was written down: %s", rel.NZBURL)
		}
		rel.Info = releaseparse.Parse(rel.Name)
		return []core.Release{rel}, nil
	}
	return w
}

// all are the files of a whole season.
func (w *newsTurning) all() string {
	var files []string
	for i := range w.episodes {
		files = append(files, epFile(i+1))
	}
	return strings.Join(files, " ")
}

func single(prefix string) func(int) string {
	return func(ep int) string { return fmt.Sprintf("nzb:%s%d=1", prefix, ep) }
}

// A whole show in a home that has nothing but Usenet: one search, one download for each
// episode, or one for all if they come as a pack.
func TestSeasonFromUsenetAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		lists   func(int) string
		fetched int
	}{
		"single episodes": {single("e"), 6},
		"a pack":          {func(ep int) string { return fmt.Sprintf("nzb:pack=2 nzb:e%d=1", ep) }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			uploads := map[string]upload{}
			w := newNewsTurning(t, 6, uploads, tc.lists)
			uploads["pack"] = upload{files: w.all()}
			for ep := range w.episodes {
				uploads[fmt.Sprint("e", ep+1)] = upload{files: epFile(ep + 1)}
			}
			w.seasons.AddsOn = func() bool { return false }
			w.Inventories = nil
			w.turns()
			if got := w.holding(); len(got) != 6 || w.searches != 1 || len(w.fetched) != tc.fetched || w.checked != 6 || len(w.sent) != 0 {
				t.Errorf("holds %v after %d searches, fetched %v, %d checks, sent %v", got, w.searches, w.fetched, w.checked, w.sent)
			}
			for i := range w.episodes {
				if b := must(w.Store.Bindings(t.Context(), w.of(i+1).ID))[0]; b.FilePath != epFile(i+1) {
					t.Errorf("episode %d has %q", i+1, b.FilePath)
				}
			}
		})
	}
}

// A home with an account and Usenet: what has a torrent gets that, what has none its NZB,
// from the one search.
func TestSeasonFromBoth(t *testing.T) {
	uploads := map[string]upload{"e5": {files: epFile(5)}, "e6": {verdict: core.CopyMissing}, "f6": {files: epFile(6)}}
	w := newNewsTurning(t, 6, uploads, func(ep int) string {
		switch ep {
		case 5:
			return "nzb:e5=1"
		case 6:
			return "nzb:e6=1 nzb:f6=1"
		}
		return fmt.Sprintf("pack=1 nzb:e%d=1", ep)
	})
	w.files = w.files[:4]
	w.turns()
	if got := w.holding(); len(got) != 6 || w.searches != 1 || strings.Join(w.fetched, " ") != "e5 e6 f6" || len(w.sent) != 1 {
		t.Errorf("holds %v after %d searches, fetched %v, sent %v", got, w.searches, w.fetched, w.sent)
	}
}

// A pack that has not all of them is downloaded once, and those that it lacks get their own.
func TestSeasonNZBPackLacksSome(t *testing.T) {
	uploads := map[string]upload{"pack": {files: "Signal.S01E03.mkv Signal.S01E04.mkv"}, "e1": {files: epFile(1)}, "e2": {files: epFile(2)}}
	w := newNewsTurning(t, 4, uploads, func(ep int) string {
		if ep > 2 {
			return "nzb:pack=1"
		}
		return fmt.Sprintf("nzb:pack=1 nzb:e%d=1", ep)
	})
	w.turns()
	if got := w.holding(); len(got) != 4 || w.searches != 1 || strings.Join(w.fetched, " ") != "pack e1 e2" {
		t.Errorf("holds %v after %d searches, fetched %v", got, w.searches, w.fetched)
	}
}

// While the indexer hands out nothing more the season waits for that, and asks for nothing,
// also not for the same again.
func TestSeasonNZBDayIsOver(t *testing.T) {
	morning := executionTime.Add(9 * time.Hour)
	uploads := map[string]upload{}
	for ep := range 6 {
		uploads[fmt.Sprint("e", ep+1)] = upload{refuse: fetchError{end: core.KeepFetchDay, until: morning}}
	}
	w := newNewsTurning(t, 6, uploads, single("e"))
	wait := w.turns()
	waits := func() (waits string, at int64) {
		check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT waits,COALESCE(look_at,0) FROM keep_seasons`).Scan(&waits, &at))
		return waits, at
	}
	if what, at := waits(); what != keep.SeasonWaitsIndexer || at != morning.UnixMilli() || wait != 9*time.Hour || len(w.fetched) != 2 || w.searches != 1 {
		t.Fatalf("waits %s for %q, fetched %v, %d searches", wait, what, w.fetched, w.searches)
	}
	clear(uploads)
	for ep := range 6 {
		uploads[fmt.Sprint("e", ep+1)] = upload{files: epFile(ep + 1)}
	}
	w.fetched = nil
	w.at(morning)
	if w.turns(); len(w.holding()) != 6 || len(w.fetched) != 6 || w.searches != 1 {
		t.Errorf("then holds %v, fetched %v, %d searches", w.holding(), w.fetched, w.searches)
	}
}

// perDay has the indexer give Keep so many downloads a day, and says what it is closed for
// if told is true, as the real one does.
func (w *newsTurning) perDay(most int, told bool) {
	spent := map[int64]int{}
	morning := func(now time.Time) time.Time { return now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour) }
	now := func() time.Time { return must(w.Store.DatabaseTime(w.T.Context())) }
	fetch := w.Usenet.Fetch
	w.Usenet.Fetch = func(ctx context.Context, r core.Release) (vault.Key, error) {
		if at := morning(now()); spent[at.Unix()] == most {
			return "", fetchError{end: core.KeepFetchDay, until: at}
		} else {
			spent[at.Unix()]++
		}
		return fetch(ctx, r)
	}
	if told {
		w.seasons.Indexers = func(ctx context.Context, unattended bool) map[string]core.KeepIndexer {
			at := morning(now())
			if spent[at.Unix()] < most {
				at = time.Time{}
			}
			return closedUntil(at)(ctx, unattended)
		}
	}
}

func (w *seasonShow) count(q string) (n int) {
	check(w.T, dbOf(w.Store).QueryRowContext(w.Context(), q).Scan(&n))
	return n
}

// A season gets one NZB a day from an indexer with four: Keep has half of them, and the last of
// that is for what people press for. So it goes on, however long that takes:
// no episode is given up, and it is searched for again only when the list is a week old, as
// often as any season (three times in all). In vain is begun only what has the
// second place while the day's last download is under way, or if only the downloads can say
// that the day is over, one for each place.
func TestSeasonNZBOneADay(t *testing.T) {
	const episodes = 24
	for _, told := range []bool{true, false} {
		uploads := map[string]upload{}
		w := newNewsTurning(t, episodes, uploads, single("e"))
		for ep := range episodes {
			uploads[fmt.Sprint("e", ep+1)] = upload{files: epFile(ep + 1)}
		}
		w.perDay(core.UnattendedShare(4/2), told)
		for day := range episodes {
			w.at(executionTime.Add(time.Duration(day) * 24 * time.Hour))
			w.turns()
			if got := w.holding(); len(got) != day+1 {
				t.Fatalf("told %t, day %d: holds %v", told, day+1, got)
			}
		}
		jobs, leads := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE kind='season'`), w.count(`SELECT COUNT(*) FROM keep_history WHERE event='`+keep.EventSeasonLead+`'`)
		if w.searches != 3 || len(w.fetched) != episodes || jobs != leads || told && jobs >= 2*episodes || jobs >= 3*episodes {
			t.Errorf("told %t: %d searches, %d downloads, %d jobs, %d in the history", told, w.searches, len(w.fetched), jobs, leads)
		}
	}
}

// Torrents do not wait for the places of NZBs, nor these for theirs.
func TestSeasonOfBothWhilePlaying(t *testing.T) {
	uploads := map[string]upload{}
	for ep := range 6 {
		uploads[fmt.Sprint("e", ep+1)] = upload{files: epFile(ep + 1)}
	}
	w := newNewsTurning(t, 6, uploads, func(ep int) string {
		if ep > 3 {
			return fmt.Sprintf("web%d=1", ep)
		}
		return fmt.Sprintf("nzb:e%d=1", ep)
	})
	files := w.files
	w.files, w.playing = files[3:], true
	w.turns()
	if got := fmt.Sprint(w.holding()); got != "[4 5 6]" || len(w.sent) == 0 || w.checked != 0 || w.searches != 1 {
		t.Fatalf("during the play: holds %s, sent %v, %d checks, %d searches", got, w.sent, w.checked, w.searches)
	}
	w.playing = false
	w.at(executionTime.Add(15 * time.Minute))
	if w.turns(); len(w.holding()) != 6 || w.searches != 1 {
		t.Errorf("after it: holds %v, %d searches", w.holding(), w.searches)
	}
}

// Whoever a job has to wait for, it does not keep its place meanwhile: the others go on, and
// it is tried again when its time has come.
func TestSeasonNZBWaitsWithoutItsPlace(t *testing.T) {
	const later = 20 * time.Hour
	for name, tc := range map[string]struct {
		upload upload
		state  string
		wait   time.Duration
	}{
		"the indexer says when":            {upload{refuse: fetchError{sent: true, end: core.KeepFetchLater, until: executionTime.Add(later)}}, keep.SeasonWaitsIndexer, later},
		"the indexer does not answer":      {upload{refuse: fetchError{end: core.KeepFetchLater}}, keep.SeasonWaitsDue, keep.NZBAgain},
		"it says when, which is very near": {upload{refuse: fetchError{sent: true, end: core.KeepFetchLater, until: executionTime.Add(time.Second)}}, keep.SeasonWaitsDue, keep.NZBAgain},
		"no word of the providers":         {upload{layout: "?"}, keep.SeasonWaitsDue, keep.NZBAgain},
	} {
		t.Run(name, func(t *testing.T) {
			uploads := map[string]upload{"x1": tc.upload, "x2": tc.upload}
			w := newNewsTurning(t, 6, uploads, func(ep int) string {
				if ep < 3 {
					return fmt.Sprintf("nzb:x%d=1", ep)
				}
				return fmt.Sprintf("nzb:e%d=1", ep)
			})
			for ep := range 6 {
				uploads[fmt.Sprint("e", ep+1)] = upload{files: epFile(ep + 1)}
			}
			layout := w.Usenet.Layout
			w.Usenet.Layout = func(ctx context.Context, rec *vault.Record, r core.Release, file string, yield func() bool) (*vault.Layout, string, error) {
				if l, said, err := layout(ctx, rec, r, file, yield); said != "?" {
					return l, said, err
				}
				return nil, "", errors.New("slow")
			}
			found := w.found
			w.found = func(ep int) ([]core.Release, []int) { // the two are at another indexer
				rows, steps := found(ep)
				if ep < 3 {
					rows[0].IndexerID = "slow"
				}
				return rows, steps
			}
			wait := w.turns()
			var state string
			check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT waits FROM keep_seasons`).Scan(&state))
			if got := fmt.Sprint(w.holding()); got != "[3 4 5 6]" || state != tc.state || wait != tc.wait || len(must(w.Store.DueJobs(t.Context(), 9))) != 0 || w.count(`SELECT COUNT(*) FROM keep_jobs WHERE kind='season' AND status IN ('queued','running','waiting')`) != 0 {
				t.Fatalf("holds %s, waits %s for %q", got, wait, state)
			}
			uploads["x1"], uploads["x2"] = upload{files: epFile(1)}, upload{files: epFile(2)}
			w.at(executionTime.Add(wait))
			if w.turns(); len(w.holding()) != 6 || w.searches != 1 {
				t.Errorf("then holds %v after %d searches", w.holding(), w.searches)
			}
		})
	}
}

// An account that takes no add for a long time is as good as a full one: what is there as an
// NZB goes at once, and the rest waits for the account. A short pause is waited out.
func TestSeasonBesideAPausedAccount(t *testing.T) {
	for pause, want := range map[time.Duration]string{time.Hour: "[1]", 10 * time.Minute: "[1 2]"} {
		uploads := map[string]upload{"e1": {files: epFile(1)}}
		w := newNewsTurning(t, 2, uploads, func(ep int) string { return strings.TrimSpace("pack=1 " + []string{"nzb:e1=1", ""}[ep-1]) })
		w.seasons.Takers = func() []string { return []string{"one cred"} }
		w.seasons.Pauses = func(context.Context) map[string]time.Time {
			return map[string]time.Time{"one cred": executionTime.Add(pause)}
		}
		wait := w.turns()
		if got := fmt.Sprint(w.holding()); got != want || w.searches != 1 || pause == time.Hour && (wait != pause || len(w.sent) != 0) {
			t.Errorf("%s: holds %s, waits %s, sent %v, %d searches", pause, got, wait, w.sent, w.searches)
		}
		w.seasons.Pauses = nil
		w.at(executionTime.Add(pause))
		if w.turns(); len(w.holding()) != 2 {
			t.Errorf("%s, and then: holds %v", pause, w.holding())
		}
	}
}

// closedUntil is an indexer that is there and gives Keep nothing until then.
func closedUntil(at time.Time) func(context.Context, bool) map[string]core.KeepIndexer {
	return func(_ context.Context, unattended bool) map[string]core.KeepIndexer {
		if !unattended {
			panic("nobody waits for a season's NZBs")
		}
		return map[string]core.KeepIndexer{"news": {Until: at}}
	}
}

// edited is what an edit of the settings does (runner.SearchesChanged).
func (w *newsTurning) edited() {
	w.seasons.SearchesEdited()
	must(w.Store.SearchesEdited(w.Context()))
}

func (w *newsTurning) waits() (state string) {
	check(w.T, dbOf(w.Store).QueryRowContext(w.Context(), `SELECT waits FROM keep_seasons`).Scan(&state))
	return state
}

// What a season waits for is over at once when the household gets it in another way, or no
// longer from there, or when somebody gives an indexer other limits.
func TestSeasonWaitsForWhatIsThere(t *testing.T) {
	day := executionTime.Add(20 * time.Hour)
	full := func(w *newsTurning) {
		w.seasons.Takers = func() []string { return []string{"one cred"} }
		w.seasons.Pauses = func(context.Context) map[string]time.Time { return map[string]time.Time{"one cred": day} }
	}
	closed := func(w *newsTurning) {
		w.seasons.Indexers = closedUntil(day)
	}
	for name, tc := range map[string]struct {
		lists         string
		before, after func(w *newsTurning)
		waits, then   string
		holds         int
	}{
		"no account any more": {"web=1", full, func(w *newsTurning) { w.seasons.AddsOn = func() bool { return false } }, keep.SeasonWaitsAccount, keep.SeasonWaitsDue, 0},
		"no Usenet any more":  {"nzb:e1=1", closed, func(w *newsTurning) { w.set = "" }, keep.SeasonWaitsIndexer, keep.SeasonWaitsDue, 0},
		"Usenet is new":       {"nzb:e1=1 web=1", func(w *newsTurning) { full(w); w.set = "" }, func(w *newsTurning) { w.set = "set" }, keep.SeasonWaitsAccount, "", 1},
		"an account is new": {"nzb:e1=1 pack=1", func(w *newsTurning) { closed(w); w.seasons.AddsOn = func() bool { return false } },
			func(w *newsTurning) { w.seasons.AddsOn = func() bool { return true } }, keep.SeasonWaitsIndexer, "", 1},
		"other limits, after a download was refused": {"nzb:e1=1", func(w *newsTurning) {
			w.uploads["e1"] = upload{refuse: fetchError{end: core.KeepFetchDay, until: day}}
			w.seasons.Indexers = func(ctx context.Context, unattended bool) map[string]core.KeepIndexer {
				if len(w.fetched) == 0 {
					return closedUntil(time.Time{})(ctx, unattended)
				}
				return closedUntil(day)(ctx, unattended)
			}
		}, func(w *newsTurning) {
			w.uploads["e1"] = upload{files: epFile(1)}
			w.seasons.Indexers = closedUntil(time.Time{})
			w.edited()
		}, keep.SeasonWaitsIndexer, "", 1},
		"other limits, before the season is looked at": {"nzb:e1=1", func(w *newsTurning) {
			w.seasons.Indexers = closedUntil(time.Time{})
			w.uploads["e1"] = upload{refuse: fetchError{end: core.KeepFetchDay, until: day}}
		}, func(w *newsTurning) {
			w.uploads["e1"] = upload{files: epFile(1)}
			w.edited()
		}, keep.SeasonWaitsIndexer, "", 1},
		"the indexer is switched off": {"nzb:e1=1", closed, func(w *newsTurning) {
			w.seasons.Indexers = func(context.Context, bool) map[string]core.KeepIndexer { return map[string]core.KeepIndexer{} }
			w.edited()
		}, keep.SeasonWaitsIndexer, keep.SeasonWaitsDue, 0},
		"other limits": {"nzb:e1=1", closed, func(w *newsTurning) {
			w.seasons.Indexers = nil
			w.edited()
		}, keep.SeasonWaitsIndexer, "", 1},
	} {
		w := newNewsTurning(t, 1, map[string]upload{"e1": {files: epFile(1)}}, func(int) string { return tc.lists })
		tc.before(w)
		w.turns()
		if got := w.waits(); got != tc.waits || len(w.holding()) != 0 {
			t.Errorf("%s: waits for %q first", name, got)
		}
		tc.after(w)
		w.turns()
		if got := w.waits(); len(w.holding()) != tc.holds || got != tc.then && tc.holds == 0 || w.searches != 1 {
			t.Errorf("%s: holds %v, waits for %q after %d searches", name, w.holding(), got, w.searches)
		}
	}
}

// An edit wakes who waits for an indexer, also in line for something else, but not all that
// are in line.
func TestSearchesEditedWakesSeasons(t *testing.T) {
	w := newNewsTurning(t, 1, map[string]upload{}, single("e"))
	w.turns()
	for _, tc := range []struct {
		waits string
		at    any
		woken int
	}{
		{keep.SeasonWaitsIndexer, 1, 1}, {keep.SeasonWaitsLead, 1, 1}, {keep.SeasonWaitsLead, nil, 0}, {keep.SeasonWaitsDue, 1, 0},
	} {
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_seasons SET waits=?,look_at=?`, tc.waits, tc.at))
		if n := must(w.Store.SearchesEdited(t.Context())); n != tc.woken {
			t.Errorf("%s at %v: %d woken", tc.waits, tc.at, n)
		}
	}
}

// The other episodes of a pack that took the day's last download do not wait for the next one.
func TestSeasonNZBSavedNeedsNoIndexer(t *testing.T) {
	w := newNewsTurning(t, 6, map[string]upload{}, func(int) string { return "nzb:pack=1" })
	w.uploads["pack"] = upload{files: w.all()}
	w.perDay(1, true)
	if w.turns(); len(w.holding()) != 6 || len(w.fetched) != 1 || w.searches != 1 {
		t.Errorf("holds %v after %d downloads and %d searches", w.holding(), len(w.fetched), w.searches)
	}
}

// A new post that took the day's last download and is not on all servers yet is checked again
// when it is two hours old, and does not wait for its indexer.
func TestSeasonNewPost(t *testing.T) {
	for name, set := range map[string]func(up *upload, r *core.Release){
		"its NZB says when it was posted": func(up *upload, _ *core.Release) { up.posted = executionTime.Add(-time.Minute) },
		"its indexer lists it":            func(_ *upload, r *core.Release) { r.PubDate = executionTime.Add(-time.Minute) },
		"its indexer says when it was posted": func(_ *upload, r *core.Release) {
			r.PubDate, r.UsenetDate = executionTime.Add(-9*time.Hour), executionTime.Add(-time.Minute)
		},
	} {
		w := newNewsTurning(t, 1, map[string]upload{}, single("e"))
		found, up := w.found, upload{files: epFile(1), verdict: core.CopyMissing}
		w.found = func(ep int) ([]core.Release, []int) {
			rows, steps := found(ep)
			for i := range rows {
				set(&up, &rows[i])
			}
			return rows, steps
		}
		w.found(1)
		w.uploads["e1"] = up
		w.perDay(1, true)
		if wait := w.turns(); len(w.holding()) != 0 || wait != 119*time.Minute || w.waits() != keep.SeasonWaitsDue || w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status='waiting'`) != 0 {
			t.Errorf("%s: holds %v, waits %s for %q", name, w.holding(), wait, w.waits())
			continue
		}
		w.uploads["e1"] = upload{files: epFile(1)}
		w.at(executionTime.Add(119 * time.Minute))
		if w.turns(); len(w.holding()) != 1 || len(w.fetched) != 1 || w.searches != 1 {
			t.Errorf("%s: then holds %v after %v and %d searches, waits for %q", name, w.holding(), w.fetched, w.searches, w.waits())
		}
	}
}

// Where neither the NZB nor its indexer has a date, a post is as old as the first time that a
// feed listed it.
func TestNewPostByItsFeed(t *testing.T) {
	ago := func(d time.Duration) int64 { return executionTime.Add(-d).UnixMilli() }
	for name, tc := range map[string]struct {
		posted, listed int64
		tried          string
	}{
		"listed just now":                     {listed: ago(time.Hour), tried: "a held"},
		"listed long ago":                     {listed: ago(3 * time.Hour), tried: "a articles-missing"},
		"posted long ago, listed just now":    {posted: ago(3 * time.Hour), listed: ago(time.Hour), tried: "a articles-missing"},
		"posted tomorrow, listed just now":    {posted: ago(-time.Hour), listed: ago(time.Hour), tried: "a held"},
		"posted tomorrow, and nobody says so": {posted: ago(-time.Hour), tried: "a articles-missing"},
	} {
		w := newNewsShow(t, map[string]upload{"a": {verdict: core.CopyMissing}})
		j := w.giveNZBs(2, "1080 a")
		p := nzbPick(2, "1080 a")
		p.Posted, p.Listed = tc.posted, tc.listed
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET resume_release=? WHERE id=?`, p.Encode(), j.ID))
		if j = follow(t, w.Sources, must(w.Store.Job(t.Context(), j.ID))); strings.ReplaceAll(tried(j), "@2", "") != tc.tried {
			t.Errorf("%s: tried %q", name, tried(j))
		}
	}
}

// If a saved NZB is gone from the store, that is found out once: then it waits for its
// indexer like any other.
func TestSeasonNZBSavedAndGone(t *testing.T) {
	w := newNewsTurning(t, 6, map[string]upload{}, func(int) string { return "nzb:pack=1" })
	w.uploads["pack"] = upload{files: w.all()}
	w.perDay(1, true)
	indexers, gone := w.seasons.Indexers, false
	w.seasons.Indexers = func(ctx context.Context, unattended bool) map[string]core.KeepIndexer {
		if !gone && len(w.holding()) == 1 {
			gone = true
			for _, table := range []string{"vault_aliases", "vault_releases", "keep_grabs"} {
				must(dbOf(w.Store).ExecContext(ctx, `DELETE FROM `+table))
			}
		}
		return indexers(ctx, unattended)
	}
	w.turns()
	if jobs := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE kind='season'`); !gone || len(w.holding()) != 1 || jobs != 2 || w.waits() != keep.SeasonWaitsIndexer {
		t.Errorf("gone %t, holds %v after %d jobs, waits for %q", gone, w.holding(), jobs, w.waits())
	}
}

// Nothing is begun for an NZB whose indexer is off or gone, however long. Once it is back the
// daily pass of the show brings the season to it, also when it was searched often enough.
func TestSeasonNZBOfNoIndexer(t *testing.T) {
	for name, tc := range map[string]struct {
		back     int // the day, 0 for never
		searches int // by then
	}{
		"gone": {}, "back after a day": {back: 1}, "back after two weeks": {back: 14},
		"gone, no search left": {searches: 3}, "back after a day, no search left": {back: 1, searches: 3}, "back after two weeks, no search left": {back: 14, searches: 3},
	} {
		w := newNewsTurning(t, 1, map[string]upload{"e1": {files: epFile(1)}}, single("e"))
		w.seasons.Indexers = closedUntil(executionTime.Add(time.Hour)) // the list is made while it is there
		w.turns()
		if tc.searches > 0 {
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_season_candidates SET searches=?`, tc.searches))
		}
		w.seasons.Indexers = func(context.Context, bool) map[string]core.KeepIndexer {
			return map[string]core.KeepIndexer{"other": {}}
		}
		held := 0
		for day := range 30 {
			w.at(executionTime.Add(time.Duration(day) * 24 * time.Hour))
			if tc.back > 0 && day == tc.back {
				w.seasons.Indexers = closedUntil(time.Time{})
			}
			w.pass()
			if w.turns(); held == 0 && len(w.holding()) == 1 {
				held = day
			}
		}
		if jobs := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE kind='season'`); held != tc.back || jobs != min(tc.back, 1) || tc.searches > 0 && w.searches != 1 {
			t.Errorf("%s: held on day %d, %d jobs, %d searches", name, held, jobs, w.searches)
		}
	}
}

// A lead that could not be written down is tried again, and the season is not passed over.
func TestSeasonLeadThatCannotBegin(t *testing.T) {
	w := newNewsTurning(t, 1, map[string]upload{"e1": {files: epFile(1)}}, single("e"))
	db, on, off := dbOf(w.Store), `CREATE TRIGGER no_job BEFORE INSERT ON keep_jobs BEGIN SELECT RAISE(ABORT,'injected'); END`, `DROP TRIGGER no_job`
	if store.DialectOf(db) == store.Postgres {
		must(db.ExecContext(t.Context(), `CREATE FUNCTION no_job() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$ LANGUAGE plpgsql`))
		on, off = `CREATE TRIGGER no_job BEFORE INSERT ON keep_jobs FOR EACH ROW EXECUTE FUNCTION no_job()`, `DROP TRIGGER no_job ON keep_jobs`
	}
	must(db.ExecContext(t.Context(), on))
	failed := false
	for range 20 {
		if _, _, err := w.seasons.Next(t.Context()); err != nil {
			failed = true
			break
		}
	}
	if !failed || w.waits() != keep.SeasonWaitsLead {
		t.Fatalf("failed %t, waits for %q", failed, w.waits())
	}
	must(db.ExecContext(t.Context(), off))
	if w.turns(); len(w.holding()) != 1 {
		t.Errorf("holds %v", w.holding())
	}
}

// Beside a server that does not know such jobs, or without a provider, no season gets an NZB,
// and once that is over it goes on by itself.
func TestSeasonNZBsBegin(t *testing.T) {
	for name, tc := range map[string]struct {
		before, after func(w *newsTurning)
		wait          time.Duration
	}{
		"an older server": {func(w *newsTurning) {
			w.seasons.NZBsKnown = func(context.Context) (bool, error) { return false, nil }
		}, func(w *newsTurning) { w.seasons.NZBsKnown = nil }, 5 * time.Minute},
		"no provider": {func(w *newsTurning) { w.set = "" }, func(w *newsTurning) { w.set = "set" }, 0},
	} {
		for _, adds := range []bool{false, true} {
			uploads := map[string]upload{"e1": {files: epFile(1)}, "e2": {files: epFile(2)}}
			w := newNewsTurning(t, 2, uploads, single("e"))
			w.seasons.AddsOn = func() bool { return adds }
			tc.before(w)
			if wait := w.turns(); len(w.fetched) != 0 || !adds && (w.searches != 0 || wait != tc.wait) || tc.wait > 0 && wait > tc.wait {
				t.Errorf("%s, adds %v: waits %s, fetched %v, %d searches", name, adds, wait, w.fetched, w.searches)
			}
			tc.after(w)
			w.turns()
			if got := w.holding(); len(got) != 2 || w.searches != 1 {
				t.Errorf("%s, adds %v, and then: holds %v after %d searches", name, adds, got, w.searches)
			}
		}
	}
}

// Two jobs with NZBs are there at once, whatever waits for the accounts.
func TestSeasonNZBPlaces(t *testing.T) {
	w := newNewsTurning(t, 6, nil, single("e"))
	for range 100 {
		if did, _, err := w.seasons.Next(t.Context()); err != nil || !did {
			check(t, err)
			break
		}
	}
	if jobs := must(w.Store.DueJobs(t.Context(), 10)); len(jobs) != 2 {
		t.Errorf("%d jobs", len(jobs))
	}
}

// An account that cannot be read may have the episodes: NZBs wait an hour for it, once for
// all of them, and what an account can take does not.
func TestSeasonNZBWaitsForAnUnreadAccount(t *testing.T) {
	uploads := map[string]upload{"e1": {files: epFile(1)}, "e2": {files: epFile(2)}}
	w := newNewsTurning(t, 2, uploads, single("e"))
	w.account.Err = core.ErrWaitingForSlot
	w.seasons.Unread = func() bool { return true }
	if wait := w.turns(); wait != time.Hour || len(w.fetched) != 0 || w.searches != 1 {
		t.Fatalf("waits %s, fetched %v, %d searches", wait, w.fetched, w.searches)
	}
	w.at(executionTime.Add(time.Hour))
	if w.turns(); len(w.holding()) != 2 || w.searches != 1 {
		t.Errorf("an hour later: holds %v after %d searches", w.holding(), w.searches)
	}
}

// The feeds bring the NZB of a new episode: it is had without a search, at once also while
// the accounts are full, and not in a home that saves none.
func TestSeasonNZBFromAFeed(t *testing.T) {
	late := func(w *newsTurning) {
		for ep := range 2 {
			w.uploads[fmt.Sprint("e", ep+1)] = upload{files: epFile(ep + 1), verdict: core.CopyMissing}
		}
	}
	for name, tc := range map[string]struct {
		change func(w *newsTurning)
		holds  int
		why    error // the first one cannot be proven
	}{
		"Usenet alone":      {func(w *newsTurning) { w.seasons.AddsOn = func() bool { return false } }, 2, nil},
		"beside an account": {func(*newsTurning) {}, 2, nil},
		// It is taken after all else, and no search lists it.
		"nobody can prove one": {func(*newsTurning) {}, 2, core.ErrCopyProviderContradicts},
		"the accounts are full": {func(w *newsTurning) {
			w.seasons.Takers = func() []string { return []string{"one cred"} }
			must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO keep_account_full(credential_fp,until) VALUES('one cred',?)`, executionTime.Add(6*time.Hour).UnixMilli()))
		}, 2, nil},
		"no provider":                     {func(w *newsTurning) { w.set = "" }, 0, nil},
		"a server does not have them yet": {late, 0, nil},
		"nor before their indexer's day is over": {func(w *newsTurning) {
			late(w)
			w.perDay(2, true)
		}, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			uploads := map[string]upload{"e1": {files: epFile(1), why: tc.why}, "e2": {files: epFile(2)}}
			lists := func(int) string { return "" }
			w := newNewsTurning(t, 2, uploads, func(ep int) string { return lists(ep) })
			tc.change(w)
			w.turns() // nothing is found
			searches, brought := w.searches, false
			var rows []core.FedRelease
			lists = single("e")
			for ep := range 2 {
				found, _ := w.found(ep + 1)
				rows = append(rows, core.FedRelease{Release: found[0], First: executionTime})
			}
			lists = func(int) string { return "" }
			feeds := &keep.Feeds{
				Rows: func(context.Context, []string, *core.FeedPlace, int) ([]core.FedRelease, *core.FeedPlace, error) {
					return rows, nil, nil
				},
				Since: func(_ context.Context, after core.FeedMark, _ int) (news []core.FeedNews, _ error) {
					if !brought {
						brought = true
						news = append(news, core.FeedNews{FeedMark: core.FeedMark{First: executionTime, FeedPlace: core.FeedPlace{ID: "e1", Source: "news"}}, Keys: releaseparse.TitleFeedKeys(core.IDs{}, []string{"Signal"})})
					}
					return news, nil
				},
				Titles: func(_ context.Context, keys []core.RatingKey) ([]core.Title, error) {
					return []core.Title{{Key: keys[0], Type: core.TypeShow, Title: "Signal"}}, nil
				},
				Title: func(_ context.Context, key core.RatingKey) (*core.Title, error) { return epTitle(key), nil },
				Rank: func(_ context.Context, of []core.KeepSeasonEpisode, rows []core.Release, _ func() bool) (out []core.KeepSeasonReview) {
					for _, e := range of {
						var r core.KeepSeasonReview
						for _, row := range rows {
							if row.GUID == fmt.Sprint("e", e.Title.Episode) {
								r.Eligible, r.Steps = []core.Release{row}, []int{1}
							}
						}
						r.Ranked = true
						out = append(out, r)
					}
					return out
				},
				Later: func(r core.Release) (core.Release, bool) {
					r.NZBURL, _, _ = strings.Cut(r.NZBURL, "?")
					return r, true
				},
			}
			w.seasons.Stored = w.Usenet.StoredAll
			w.seasons.Feeds = func() *keep.Feeds { return feeds }
			w.seasons.FeedsRead()
			w.turns()
			if uploads["e1"].verdict == core.CopyMissing { // by when the feed listed them, for nobody says when they were posted
				if len(w.fetched) != 2 || len(w.holding()) != 0 {
					t.Fatalf("fetched %v, holds %v", w.fetched, w.holding())
				}
				tc.holds, uploads["e1"], uploads["e2"] = 2, upload{files: epFile(1)}, upload{files: epFile(2)}
				w.at(executionTime.Add(2 * time.Hour))
				w.turns()
			}
			if got := w.holding(); len(got) != tc.holds || w.searches != searches || len(w.fetched) != tc.holds || len(w.sent) != 0 {
				t.Errorf("holds %v after %d searches more, fetched %v", got, w.searches-searches, w.fetched)
			}
			if tc.why != nil && w.checked > 3 {
				t.Errorf("%d checks", w.checked)
			}
		})
	}
}

// An NZB of the season's list that is stored is had although its indexer gives out nothing, also
// in a home that reads no feeds.
func TestSeasonStoredWithoutFeeds(t *testing.T) {
	w := newNewsTurning(t, 1, map[string]upload{"e1": {files: epFile(1)}}, single("e"))
	w.seasons.Stored = w.Usenet.StoredAll
	rows, _ := w.found(1)
	w.put(rows[0])
	w.perDay(0, true)
	if w.turns(); len(w.holding()) != 1 || len(w.fetched) != 0 || w.searches != 1 {
		t.Errorf("holds %v, fetched %v, %d searches, waits for %q", w.holding(), w.fetched, w.searches, w.waits())
	}
}

// With other Usenet providers an NZB whose articles were gone is looked at again, without
// another download.
func TestSeasonNZBOtherProviders(t *testing.T) {
	uploads := map[string]upload{"e1": {files: epFile(1), verdict: core.CopyMissing}}
	w := newNewsTurning(t, 1, uploads, single("e"))
	w.turns()
	if len(w.holding()) != 0 || len(w.fetched) != 1 {
		t.Fatalf("holds %v, fetched %v", w.holding(), w.fetched)
	}
	if w.turns(); len(w.fetched) != 1 || w.checked != 1 {
		t.Fatalf("%d checks", w.checked)
	}
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_seasons SET misses=10,rests_until=?`, executionTime.Add(24*time.Hour).UnixMilli())) // as after ten of them
	uploads["e1"], w.set = upload{files: epFile(1)}, "another"
	if w.turns(); len(w.holding()) != 1 || len(w.fetched) != 1 || w.searches != 1 {
		t.Errorf("then holds %v, fetched %v, %d searches", w.holding(), w.fetched, w.searches)
	}
}

// An NZB that nobody can prove whole is the last thing that a season takes for an episode: not
// before the others of its list, and none while something else is on its way or waited for. If
// there is nothing else it is taken as it is saved, without another search or download.
func TestSeasonTakesWhatNobodyCanProveLast(t *testing.T) {
	contradicts := func(ep int) upload {
		return upload{files: epFile(ep), verdict: core.CopyUnclear, why: core.ErrCopyProviderContradicts}
	}
	for _, tc := range []struct {
		name    string
		list    string
		fetched string
		has     string // the release of the episode
	}{
		{"another NZB is whole", "nzb:a=2 nzb:b=1", "a b", "b"},
		{"a torrent of a lower quality", "nzb:a=2 web1=1", "a", "web1"},
		{"nothing else", "nzb:a=2", "a", "a"},
		{"two of them", "nzb:a=2 nzb:c=1", "a c", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newNewsTurning(t, 1, map[string]upload{"a": contradicts(1), "b": {files: epFile(1)}, "c": contradicts(1)}, func(int) string { return tc.list })
			w.turns()
			b := must(w.Store.Bindings(t.Context(), w.of(1).ID))[0]
			if got := strings.TrimSuffix(b.ReleaseID, "/1"); got != tc.has || strings.Join(w.fetched, " ") != tc.fetched || w.searches != 1 {
				t.Errorf("it has %q after %d searches and the downloads %v", got, w.searches, w.fetched)
			}
		})
	}
}

package match

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A strict pin that is set while a job is at work counts at once, whatever the job is and gets:
// nothing else leaves for the title after it, and nothing else is bound. The pinned release
// itself goes on, and so does what a person has picked. Whether it is that is the resolver's word,
// by the names of the indexers' manager.
func TestPinnedMeanwhile(t *testing.T) {
	torrent, nzb := filmRows()[1], nzbRow("a", 1080)
	nzb.Name, nzb.Target, nzb.Info.Episodes = "Paper.Harbour.2025.1080p.WEB.H264-NEW", nil, nil
	nzb.Protocol, nzb.GUID, nzb.NZBURL = core.ProtocolUsenet, "https://news.example/details/a", "https://news.example/api?t=get&id=a"
	unnamed := nzb // its indexer gives no GUID
	unnamed.GUID = ""
	another := torrent
	another.ID, another.InfoHash = "another", rankedHash(77)
	indexers := newznab.NewManager(store.OpenTest(t), []config.Indexer{{ID: "news", Name: "News", URL: "https://news.example", APIKey: "secret", Enabled: true}}, newznab.Options{})
	t.Cleanup(indexers.Close)
	for _, kind := range []string{"a search", "the feeds", "a pick"} {
		for _, row := range []core.Release{torrent, nzb, unnamed} {
			for _, when := range []string{"before it leaves", "before it is bound"} {
				for _, itself := range []bool{true, false} {
					t.Run(kind+"/"+map[bool]string{true: "a torrent", false: "an NZB"}[row.Protocol == core.ProtocolTorrent]+map[bool]string{true: " without a GUID"}[row.GUID == "" && row.Protocol == core.ProtocolUsenet]+"/"+when+"/"+map[bool]string{true: "itself", false: "another"}[itself], func(t *testing.T) {
						w := newFilmRun(t)
						s := resolver.New(nil, nil, dbOf(w.Store), config.Defaults(t.TempDir()), resolver.Options{NZBOffer: indexers.OfferOf})
						t.Cleanup(func() { _ = s.Close() })
						pinned := false
						set := func(at string) {
							if at == when && !pinned {
								pinned = true
								must(s.Pin(t.Context(), w.key, "", map[bool]core.Release{true: row, false: another}[itself], ""))
							}
						}
						w.Bars = s.KeepBars
						w.Offered = func(_ context.Context, _ *core.Title, _ core.KeepAsker, r core.Release) ([]core.Release, error) {
							if w.job().Reason != keep.ReasonPicked && w.Bars(w.key, r) {
								return nil, nil
							}
							return []core.Release{r}, nil
						}
						listed := false
						w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
							if !listed {
								return nil, nil
							}
							return w.Offered(ctx, title, as, row)
						}
						w.look(40 * day)
						news := usenet(t, &w.Sources, map[string]upload{"a": {files: "Paper.Harbour.2025.mkv"}})
						left := 0
						news.before = func(string) { set("before it leaves") }
						news.during = func(string) { left++ }
						verify := w.Usenet.Check
						w.Usenet.Check = func(ctx context.Context, rec *vault.Record, m vault.Member) (core.CopyResult, error) {
							set("before it is bound")
							return verify(ctx, rec, m)
						}
						w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
							set("before it leaves")
							if err := authorize(ctx, id, q); err != nil {
								return debrid.KeepReceipt{}, err
							}
							left++
							return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
						}
						picked := kind == "a pick"
						switch listed = kind != "the feeds"; {
						case picked:
							p := keep.FoundPick(row)
							must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET reason=?,resume_release=?,wait_until=0,retry_at=0,due_at=0,revision=revision+1 WHERE id=?`, keep.ReasonPicked, p.Encode(), w.job().ID))
						case !listed:
							w.offers(row)
						}
						j := w.look(7 * day)
						if len(must(w.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))) > 0 { // the torrent is there now
							set("before it is bound")
							a := w.Inventories(t.Context())[0]
							a.Items = map[string][]debrid.KeepItem{row.InfoHash: {{ID: "item", State: debrid.ObservedFinished}}}
							a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
								return []debrid.KeepFile{file("Paper.Harbour.2025.mkv")}, nil
							}
							w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
							must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0,revision=revision+1 WHERE id=? AND status='waiting'`, j.ID))
							j = w.look(time.Minute)
						}
						if leaves := when == "before it is bound" || itself || picked; (left == 1) != leaves || left > 1 {
							t.Errorf("%d left", left)
						}
						if open := must(w.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey)); len(open) > 0 {
							t.Errorf("its add stays open: %+v", open)
						}
						if !pinned || (j.Status == keep.JobDone) != (itself || picked) || (bound(t, w.Sources, j) != "") != (itself || picked) {
							t.Errorf("bound to %q: %+v", bound(t, w.Sources, j), j)
						}
					})
				}
			}
		}
	}
}

// Whether every server knows the NZBs of a job is asked by what the job gets, wherever it has that.
func TestWhoHasToKnowTheNZB(t *testing.T) {
	asked := ""
	ask := func(what string) func(context.Context) (bool, error) {
		return func(context.Context) (bool, error) { asked = what; return true, nil }
	}
	n := &Usenet{Known: ask("an NZB"), SeasonsKnown: ask("a season's"), TitlesKnown: ask("the feeds'")}
	row := nzbRow("a", 1080)
	row.Protocol, row.GUID = core.ProtocolUsenet, "a"
	found := []keep.Pick{keep.FoundPick(row)}
	answer, fed := keep.WithAnswer("", found, false), fedRecord(keep.Job{}, row)
	for _, tc := range []struct {
		name string
		job  keep.Job
		want string
	}{
		{"a search", keep.Job{Kind: keep.JobAdd}, "an NZB"},
		{"a person's search and what it found", keep.Job{Kind: keep.JobRetry, Batch: "b", ResumeRelease: answer}, "an NZB"},
		{"a pick", keep.Job{Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: found[0].Encode()}, "an NZB"},
		{"a copy that is put back", keep.Job{Kind: keep.JobPutBack}, "an NZB"},
		{"a title that waits, from the feeds", keep.Job{Kind: keep.JobAdd, ResumeRelease: fed}, "the feeds'"},
		{"a search that waits, from the feeds", keep.Job{Kind: keep.JobRetry, Batch: "b", ResumeRelease: fed}, "the feeds'"},
		{"a copy that is put back, from the feeds", keep.Job{Kind: keep.JobPutBack, ResumeRelease: fed}, "the feeds'"},
		{"a better copy that a person asks for", keep.Job{Kind: keep.JobUpgrade, Batch: "b"}, "an NZB"},
		{"what that found", keep.Job{Kind: keep.JobUpgrade, Batch: "b", ResumeRelease: answer}, "an NZB"},
		{"a better copy from the feeds", keep.Job{Kind: keep.JobUpgrade, ResumeRelease: answer}, "the feeds'"},
		{"a season's", keep.Job{Kind: keep.JobSeason, ResumeRelease: found[0].Encode()}, "a season's"},
	} {
		must(n.knownFor(tc.job)(t.Context()))
		if asked != tc.want {
			t.Errorf("%s: it asks for %s, want %s", tc.name, asked, tc.want)
		}
	}
}

// An older server that comes up while the NZB of a better copy waits to leave keeps it here.
func TestUpgradeBesideAnOlderServer(t *testing.T) {
	r := upNZB("x", 1080)
	w := newUpWorld(t, r)
	j, knows := w.offer(r), true
	w.Usenet.Known = func(context.Context) (bool, error) { return true, nil }
	w.Usenet.TitlesKnown = func(context.Context) (bool, error) { return knows, nil }
	w.before = func(string) { knows = false }
	left := false
	w.during = func(string) { left = true }
	if j = w.run(j); left || w.binding().ReleaseID != "old" {
		t.Errorf("left %t, bound to %s: %+v", left, w.binding().ReleaseID, j)
	}
}

// Whether a title may have a release now is one question (mayTake), of a torrent and of an NZB, and
// for every kind of job: Keep is on, the version takes its kind, and no strict pin chooses another.
// The pinned one comes whatever kinds the version takes. A person's pick asks only the first.
func TestWhatATitleMayHave(t *testing.T) {
	cfg := config.Defaults(t.TempDir())
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "all"}, {Name: "torrents", Sources: &core.ReleaseSources{From: core.SourcesDebrid}}, {Name: "Usenet", Sources: &core.ReleaseSources{From: core.SourcesUsenet}}}
	indexers := newznab.NewManager(store.OpenTest(t), []config.Indexer{{ID: "news", Name: "News", URL: "https://news.example", APIKey: "secret", Enabled: true}}, newznab.Options{})
	t.Cleanup(indexers.Close)
	torrent, nzb := filmRows()[1], nzbRow("a", 1080)
	nzb.Protocol, nzb.IndexerID, nzb.GUID, nzb.NZBURL = core.ProtocolUsenet, "news", "https://news.example/details/a", "https://news.example/api?t=get&id=a"
	unnamed := nzb
	unnamed.GUID = ""
	another := torrent
	another.ID, another.InfoHash = "another", rankedHash(77)
	for _, kind := range []keep.JobKind{keep.JobAdd, keep.JobRetry, keep.JobUpgrade, keep.JobPutBack, keep.JobSeason} {
		for name, r := range map[string]core.Release{"torrent": torrent, "NZB": nzb, "NZB without a GUID": unnamed} {
			usenet := r.Protocol == core.ProtocolUsenet
			for _, tc := range []struct {
				name, profile string
				pin           *core.Release
				off, picked   bool
				want          keep.Filled
			}{
				{name: "nothing against it", profile: "all"},
				{name: "Keep is off", profile: "all", off: true, want: keep.FilledUnclear},
				{name: "another is pinned", profile: "all", pin: &another, want: keep.FilledSkipped},
				{name: "it is pinned", profile: "all", pin: &r},
				{name: "it is pinned, of a kind that is not taken", profile: map[bool]string{true: "torrents", false: "Usenet"}[usenet], pin: &r},
				{name: "its kind is not taken", profile: map[bool]string{true: "torrents", false: "Usenet"}[usenet], want: keep.FilledSkipped},
				{name: "its kind alone is taken", profile: map[bool]string{false: "torrents", true: "Usenet"}[usenet]},
				{name: "picked, another is pinned", profile: "all", pin: &another, picked: true},
				{name: "picked, its kind is not taken", profile: map[bool]string{true: "torrents", false: "Usenet"}[usenet], picked: true},
				{name: "picked, Keep is off", profile: "all", off: true, picked: true, want: keep.FilledUnclear},
			} {
				t.Run(string(kind)+"/"+name+"/"+tc.name, func(t *testing.T) {
					s := resolver.New(nil, nil, store.OpenTest(t), cfg, resolver.Options{NZBOffer: indexers.OfferOf})
					t.Cleanup(func() { _ = s.Close() })
					key := core.MovieKey(1)
					if tc.pin != nil {
						must(s.Pin(t.Context(), key, "", *tc.pin, ""))
					}
					pick := keep.FoundPick(r)
					p := &pass{Sources: Sources{Bars: s.KeepBars, MayCome: s.KeepMayCome, On: func() bool { return !tc.off }}, as: core.KeepAsker{Profile: tc.profile}, repairs: kind == keep.JobPutBack,
						job: keep.Job{Kind: kind, TitleKey: key, ResumeRelease: pick.Encode()}}
					if tc.picked {
						p.job.Reason = keep.ReasonPicked
					}
					if got := p.mayTake(r); got != tc.want {
						t.Errorf("%q, want %q", got, tc.want)
					}
				})
			}
		}
	}
}

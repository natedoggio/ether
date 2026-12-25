package match

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// seasonShow is a packShow whose show is kept, and searches for nothing.
type seasonShow struct {
	*packShow
	show keep.Keep
}

func newSeasonShow(t *testing.T, episodes, files int) *seasonShow {
	w := &seasonShow{packShow: newPackShow(t, episodes, files)}
	ctx := t.Context()
	w.show = must(w.Store.Add(ctx, keep.Keep{TitleKey: core.ShowKey(2), Scope: keep.ScopeShow, Profile: "HD"}, keep.Reason{Reason: "owner", Source: "9"}))
	list := core.EpisodeList{Show: core.ShowKey(2), Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: episodes, Whole: true}}}
	for i, key := range w.episodes {
		list.Episodes = append(list.Episodes, core.ListedEpisode{Key: key, Season: 1, Episode: i + 1, AirDate: executionTime.AddDate(-1, 0, i%300)})
	}
	if _, done, err := w.Store.ReconcileShow(ctx, w.show.ID, func(context.Context, core.RatingKey) (core.EpisodeList, error) { return list, nil }, 50); err != nil || !done {
		t.Fatal(done, err)
	}
	// The fixture keeps the second episode, with a job, for a person.
	two := w.of(2)
	for _, j := range must(w.Store.Jobs(ctx, two.ID)) {
		must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',due_at=NULL WHERE id=?`, j.ID))
	}
	must(dbOf(w.Store).ExecContext(ctx, `DELETE FROM keep_reasons WHERE keep_id=? AND reason='owner'`, two.ID))
	w.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		t.Error("a search")
		return nil, nil
	}
	w.InstallID = "local"
	w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{}, false, nil
	}
	w.Download = func() bool { return true }
	w.Offered = func(_ context.Context, title *core.Title, profile string, rel core.Release) ([]core.Release, error) {
		if profile != "HD" || rel.Name != pack.Name || rel.IndexerID != "idx" {
			t.Errorf("offered %+v for %s", rel, profile)
		}
		rel.Target = &core.ReleaseTarget{Season: 1, Episode: title.Episode, PackID: "parent"}
		return []core.Release{rel}, nil
	}
	return w
}

func (w *seasonShow) of(ep int) keep.Keep {
	w.Helper()
	return must(w.Store.Find(w.Context(), core.EpisodeKey(2, 1, ep), keep.ScopeTitle, keep.AutoSlot))
}

// give gives an episode the season's job for the torrent hash.
func (w *seasonShow) give(ep int, hash string) keep.Job {
	w.Helper()
	id := w.of(ep).ID
	p, _ := keep.ParsePick(pickOf(packFor(ep, hash)).encode())
	j := must(w.Store.AddJob(w.Context(), keep.Job{KeepID: id, Kind: keep.JobAdd}))
	must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_jobs SET kind=?,resume_release=? WHERE id=?`, keep.JobSeason, p.Encode(), j.ID))
	return must(w.Store.Job(w.Context(), j.ID))
}

// answers has the account answer adds with outcome. It returns what was sent.
func (w *seasonShow) answers(outcome debrid.KeepOutcome, err error) *[]string {
	sent := &[]string{}
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if outcome == "" {
			return debrid.KeepReceipt{}, err
		}
		check(w.T, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}))
		*sent = append(*sent, q.Release.InfoHash)
		r := debrid.KeepReceipt{Sent: true, Outcome: outcome, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}
		if outcome == debrid.KeepRejected || outcome == debrid.KeepFailed {
			r.ItemID = ""
		}
		return r, err
	}
	return sent
}

// answersAs is that account's Add by itself.
func (w *seasonShow) answersAs(outcome debrid.KeepOutcome) func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
	w.answers(outcome, nil)
	return w.Add
}

func (w *seasonShow) exclude(hash string, until time.Time) {
	w.Helper()
	must(dbOf(w.Store).ExecContext(w.Context(), `INSERT INTO keep_exclusions(account_fp,content_key,reason,until) VALUES('one user',?,'failed',?)`, hash, until.UnixMilli()))
}

// The job adds its one release, unless it is there, and ends when that cannot be
// had. It waits only for a download or an account, and it never searches.
func TestSeasonJob(t *testing.T) {
	hash := rankedHash(3)
	unlisted := func(w *seasonShow) { w.account.Items = nil }
	week := executionTime.Add(7 * 24 * time.Hour)
	for _, tc := range []struct {
		name    string
		setup   func(w *seasonShow)
		outcome debrid.KeepOutcome
		err     error
		want    string // status and outcome
		sent    int
		note    string // the last attempt
		end     keep.SeasonEnd
		until   time.Time
	}{
		{name: "added", outcome: debrid.KeepReady, want: "done ", sent: 1, note: "arrived"},
		{name: "on the account already", setup: func(w *seasonShow) {
			w.account.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: debrid.ObservedFinished}}}
		}, want: "done ", note: "matched"},
		{name: "downloading", outcome: debrid.KeepPending, want: "waiting downloading", sent: 1, note: "sent"},
		{name: "refused", outcome: debrid.KeepRejected, want: "failed no-release", sent: 1, note: "refused", end: keep.EndRelease},
		{name: "the login refused", outcome: debrid.KeepRejected, err: core.ErrDebridAuth, want: "failed no-release", sent: 1, end: keep.EndAccount, until: executionTime.Add(keep.HeldFor)},
		{name: "no file for it, as the provider's add found", outcome: debrid.KeepFailed, err: core.ErrWrongContent, want: "failed no-release", sent: 1, note: keep.AttemptNoFile, end: keep.EndEpisode},
		{name: "failed", outcome: debrid.KeepFailed, want: "failed no-release", sent: 1, note: "failed", end: keep.EndRelease},
		{name: "refused before it was sent", err: core.ErrReleaseRejected, want: "failed no-release", note: "refused", end: keep.EndRelease},
		{name: "failed on the only account not long ago", setup: func(w *seasonShow) { w.exclude(hash, week) }, outcome: debrid.KeepReady, want: "failed no-release", note: "held", end: keep.EndAccount, until: week},
		{name: "does not fit any more", setup: func(w *seasonShow) {
			w.Offered = func(context.Context, *core.Title, string, core.Release) ([]core.Release, error) { return nil, nil }
		}, want: "failed no-release", note: "unfit", end: keep.EndEpisode},
		{name: "taken from another source by its pin", setup: func(w *seasonShow) {
			w.Offered = func(_ context.Context, _ *core.Title, _ string, rel core.Release) ([]core.Release, error) {
				rel.ID, rel.IndexerID = "pinned", "other"
				target := *rel.Target
				target.PackID = "elsewhere"
				rel.Target = &target
				return []core.Release{rel}, nil
			}
		}, outcome: debrid.KeepReady, want: "done ", sent: 1, note: "arrived"},
		{name: "has another target now", setup: func(w *seasonShow) {
			w.Offered = func(_ context.Context, _ *core.Title, _ string, rel core.Release) ([]core.Release, error) {
				rel.Target = &core.ReleaseTarget{Season: 1, Episode: 5, PackID: "parent"}
				return []core.Release{rel}, nil
			}
		}, want: "failed no-release", note: "unfit", end: keep.EndEpisode},
		{name: "dead", setup: func(w *seasonShow) {
			key := must(w.Vault.Put(w.Context(), vault.TorrentRecord(packFor(4, hash), []vault.TorrentFile{{Path: "f", Size: 1}}, nil)))
			check(w.T, w.Vault.MarkHealth(w.Context(), key, vault.HealthDead))
		}, want: "failed no-release", note: "refused", end: keep.EndRelease},
		{name: "not out", setup: func(w *seasonShow) {
			w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
				title := epTitle(key)
				title.Released = executionTime.AddDate(1, 0, 0)
				return title, nil
			}
		}, want: "failed no-release"},
		{name: "gone from the catalogue", setup: func(w *seasonShow) {
			w.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound }
		}, want: "failed no-release"},
		{name: "its key leads to another title", setup: func(w *seasonShow) {
			w.Title = func(context.Context, core.RatingKey) (*core.Title, error) {
				return epTitle(core.EpisodeKey(2, 1, 7)), nil
			}
		}, want: "failed no-release"},
		{name: "not known whether it fits", setup: func(w *seasonShow) {
			w.Offered = func(context.Context, *core.Title, string, core.Release) ([]core.Release, error) {
				return nil, core.ErrSourceUnavailable
			}
		}, want: "waiting waiting"},
		{name: "adds off", err: debrid.ErrKeepAddsOff, want: "waiting adds-off", note: "not-held"},
		{name: "the account full", outcome: debrid.KeepRejected, err: core.ErrDownloadLimit, want: "failed no-release", sent: 1, end: keep.EndNoRoom, until: executionTime.Add(keep.HeldFor)},
		{name: "the account has no turn for its list", setup: func(w *seasonShow) {
			w.account.Err = core.ErrWaitingForSlot
		}, want: "waiting waiting", note: "unreadable"},
		{name: "the account cannot be read", setup: func(w *seasonShow) {
			w.account.Err = core.ErrSourceUnavailable
		}, want: "waiting waiting", note: "unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSeasonShow(t, 6, 6)
			unlisted(w)
			if tc.setup != nil {
				tc.setup(w)
			}
			sent := w.answers(tc.outcome, tc.err)
			start := w.give(4, hash)
			j := w.run(w.NewPass(), start)
			last := keep.Attempt{}
			if n := len(j.Attempts); n > 0 {
				last = j.Attempts[n-1]
			}
			if got := fmt.Sprint(j.Status, " ", j.Outcome); got != tc.want || len(*sent) != tc.sent || last.Outcome != tc.note {
				t.Fatalf("%q, sent %v, attempts %+v; want %q, %d, %q", got, *sent, j.Attempts, tc.want, tc.sent, tc.note)
			}
			if j.Status == keep.JobParked && len(must(w.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))) > 0 {
				// As after a restart: its add is open, so nothing is sent again.
				if j = w.run(w.NewPass(), j); j.Status == keep.JobFailed || len(*sent) != tc.sent {
					t.Errorf("then %+v, sent %v", j, *sent)
				}
			}
			if !keep.SamePick(start.ResumeRelease, j.ResumeRelease) {
				t.Errorf("its release was lost: %s", j.ResumeRelease)
			}
			b := w.binding(j)
			if bound := j.Status == keep.JobDone; bound != (b.HoldID != 0) || bound && (b.FilePath != epFile(4) || b.BoundBy != keep.BoundByMatch) {
				t.Errorf("binding %+v", b)
			}
			if end, until := j.SeasonEnd(); end != tc.end || until.Before(tc.until) || until.Sub(tc.until) > 5*time.Minute {
				t.Errorf("about %q until %s", end, until)
			}
			if j.Status == keep.JobParked && len(must(w.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))) == 0 {
				// Nothing is on its way: a day later it is over.
				late := executionTime.Add(keep.SeasonJobWait)
				w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return late, nil })
				if j.WaitUntil.After(late) {
					t.Errorf("not looked at before %s", j.WaitUntil)
				}
				want, most := keep.EndAccount, late.Add(keep.HeldFor)
				if j.Reason == keep.ReasonWaitingForSlot {
					want, most = keep.EndNoRoom, late // nobody says until when
				}
				j = w.run(w.NewPass(), j)
				if end, until := j.SeasonEnd(); end != want || !until.Equal(most) {
					t.Errorf("then about %q until %s: %+v", end, until, j)
				}
			}
			if warned, _, err := w.Store.Attention(t.Context()); err != nil || warned {
				t.Errorf("warns %t %v", warned, err)
			}
		})
	}
}

// Of what the show holds the job takes its own torrent, and no other one.
func TestSeasonJobTakesItsOwn(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	sent := w.answers(debrid.KeepReady, nil)
	if j := w.run(w.NewPass(), w.give(2, fixtureHash)); j.Status != keep.JobDone {
		t.Fatalf("lead %+v", j)
	}
	if j := w.run(w.NewPass(), w.give(3, fixtureHash)); j.Status != keep.JobDone || len(*sent) != 0 {
		t.Fatalf("held: %+v, sent %v", j, *sent)
	}
	j := w.run(w.NewPass(), w.give(4, rankedHash(3)))
	if j.Status != keep.JobDone || !slices.Equal(*sent, []string{rankedHash(3)}) {
		t.Fatalf("job %+v, sent %v", j, *sent)
	}
	if h, _, err := w.Store.TorrentHold(t.Context(), rankedHash(3)); err != nil || h.ID != w.binding(j).HoldID {
		t.Errorf("bound to %+v, %v", w.binding(j), err)
	}
}

// sendTo has the episode's job send the torrent hash, which is finished on the
// account then and handed to the job by the leader's reading.
func (w *seasonShow) sendTo(ep int, hash string) keep.Job {
	w.Helper()
	w.account.Items = nil
	w.answers(debrid.KeepPending, nil)
	return w.arrives(w.run(w.NewPass(), w.give(ep, hash)), hash)
}

// arrives has what j has sent finished, by the leader's reading.
func (w *seasonShow) arrives(j keep.Job, hash string) keep.Job {
	w.Helper()
	ctx := w.Context()
	w.account.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: debrid.ObservedFinished}}}
	at := executionTime.Add(time.Hour)
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
	open := must(w.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
	if len(open) != 1 {
		w.Fatalf("open %+v", open)
	}
	w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{ClaimID: open[0].ClaimID, InstallID: "local", State: "acked", Origin: "created", Proof: "strong", Lane: "keep-add", ItemID: "item"}, true, nil
	}
	must(w.Store.SettleDispatch(ctx, keep.Settler{Node: "node"}, keep.Settlement{DispatchID: open[0].ID,
		Claim:   keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong, KeepLane: true, ClaimID: open[0].ClaimID, InstallID: "local", ItemID: "item"},
		Reading: keep.Reading{State: keep.ReadComplete, At: at, Item: keep.ItemUsable, ItemID: "item"}}, runner.Continuation(runner.Result{})))
	return must(w.Store.Job(ctx, j.ID))
}

// The torrent is there without a file for the job's own episode, or with one
// that a rule of it does not take any more. That ends the job and says nothing of
// the torrent: the next episode's job finds it on the account and sends nothing.
func TestSeasonLeadWithoutItsFile(t *testing.T) {
	hash := rankedHash(3)
	for _, tc := range []struct {
		name  string
		setup func(w *seasonShow)
		last  string
	}{
		{"not in it", func(w *seasonShow) { w.files = slices.Delete(w.files, 3, 4) }, keep.AttemptNoFile},
		{"another show's in its place", func(w *seasonShow) { w.files[3] = file("Harbour.Lights.S01E04.mkv") }, keep.AttemptNoFile},
		{"blocked while it was on its way", func(w *seasonShow) {
			w.Bars = func(key core.RatingKey, rel core.Release) bool {
				if rel.Name != pack.Name || rel.TorrentInfoHash() != hash {
					t.Errorf("asked about %+v", rel)
				}
				return key == core.EpisodeKey(2, 1, 4)
			}
		}, keep.AttemptUnfit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSeasonShow(t, 6, 6)
			ctx := t.Context()
			tc.setup(w)
			j := w.sendTo(4, hash)
			j = w.run(w.NewPass(), j)
			last, _ := j.LastAttempt()
			if end, _ := j.SeasonEnd(); end != keep.EndEpisode || last.Outcome != tc.last || j.Adds != 1 || w.binding(j).HoldID != 0 {
				t.Fatalf("job %+v", j)
			}
			if open := must(w.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)); len(open) != 0 {
				t.Fatalf("open %+v", open)
			}
			if _, _, err := w.Store.TorrentHold(ctx, hash); !errors.Is(err, keep.ErrNotFound) {
				t.Errorf("held for nobody: %v", err)
			}
			w.answers("", errors.New("sent again"))
			next := w.run(w.NewPass(), w.give(3, hash))
			if b := w.binding(next); next.Status != keep.JobDone || next.Adds != 0 || b.FilePath != epFile(3) {
				t.Fatalf("next %+v, binding %+v", next, b)
			}
			got, err := w.bind(hash, 6)
			if err != nil || count(got, keep.FilledBound) != 4 || got[4] == keep.FilledBound {
				t.Fatal(got, err)
			}
			if n := w.ready(); n != 5 {
				t.Errorf("%d ready", n)
			}
		})
	}
}

// Nothing is sent for a torrent that an account has with another show's file in the
// episode's place.
func TestSeasonTorrentWithAnothersFile(t *testing.T) {
	w, hash := newSeasonShow(t, 6, 6), rankedHash(3)
	w.files[3] = file("Harbour.Lights.S01E04.mkv")
	w.account.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: debrid.ObservedFinished}}}
	w.answers("", errors.New("sent"))
	j := w.run(w.NewPass(), w.give(4, hash))
	last, _ := j.LastAttempt()
	if end, _ := j.SeasonEnd(); end != keep.EndEpisode || last.Outcome != keep.WrongFile || j.Adds != 0 {
		t.Errorf("%+v", j)
	}
}

// Both read a finished item by one proof: the file choice, and no name of
// another episode or show.
func TestSeasonFileNames(t *testing.T) {
	const release = "Signal.S01.1080p.WEB-DL-GRP"
	title := epTitle(core.EpisodeKey(2, 1, 4))
	title.AbsoluteEpisode = 17
	target := &core.ReleaseTarget{Season: 1, Episode: 4, Aliases: []core.EpisodeNumber{{Season: 5, Episode: 2}}}
	title.ShowTitle, title.ShowAlternativeTitles = "Signal", []string{"Das Zeichen"}
	for _, tc := range []struct {
		file    string
		beside  []string
		another bool
	}{
		{"Signal.S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"signal 1x04 fourth.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Signal.2019.S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"[Grp] Signal - 04 [1080p].mkv", []string{"[Grp] Signal - 03 [1080p].mkv"}, false},
		{"Das.Zeichen.S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"04.S02E09.mkv", []string{"Signal.S01E03.mkv"}, true},
		{"Signal.S02E04.mkv", []string{"Signal.S01E03.mkv"}, true},
		{"Signal.S01E03E04.mkv", []string{"Signal.S01E05.mkv"}, false},
		{"Signal.S01E03-E05.mkv", []string{"Signal.S01E06.mkv"}, false},
		{"Signal.S05E02.mkv", []string{"Signal.S05E01.mkv"}, false}, // an alias
		{"Signal.S01E17.mkv", []string{"Signal.S01E16.mkv"}, false}, // counted from the start
		{"Harbour.Lights.Part.4.mkv", []string{"Signal.S01E03.mkv"}, true},
		{"Signal.Part.4.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"04 - Fourth Part 2.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"04. Fourth.mkv", []string{"03. Third.mkv"}, false},
		{"04 - Fourth.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"S01E04 - Fourth.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Episode 04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Harbour.Lights.S01E04.mkv", []string{"Signal.S01E03.mkv"}, true},
		{"Harbour.Lights.S01E04.mkv", []string{"04.mkv", "Tides.S01E03.mkv"}, true},
		{"Signal/Harbour.Lights.S01E04.mkv", []string{"Signal/Signal.S01E03.mkv"}, true},
		{"[Grp] Harbour Lights - 04 [1080p].mkv", []string{"Signal.S01E03.mkv"}, true},
		{"Harbour.Lights.1x04.mkv", []string{"Signal.S01E03.mkv"}, true},
		// The show under a name nobody listed, as it is of every file.
		{"Harbour.Lights.S01E04.mkv", []string{"Harbour.Lights.S01E03.mkv", "extras/interview.mkv"}, false},
		// Without a show in the file's name, its folders say it.
		{"Harbour Lights/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Harbour Lights/04.mkv", []string{"Signal/03.mkv"}, true},
		{"Harbour Lights/[Grp] 04.mkv", []string{"Signal/[Grp] 03.mkv"}, true},
		{"Harbour Lights/Season 1/S01E04.mkv", []string{"Signal/Season 1/S01E03.mkv"}, true},
		{"Harbour Lights/\u0421\u0435\u0437\u043e\u043d 1/S01E04.mkv", []string{"Signal/\u0421\u0435\u0437\u043e\u043d 1/S01E03.mkv"}, true},
		{"Harbour Lights/T01/S01E04.mkv", []string{"Signal/T01/S01E03.mkv"}, true},
		{"Both/Harbour.Lights.S01.1080p.WEB-DL-GRP/S01E04.mkv", []string{"Both/Signal.S01.1080p.WEB-DL-GRP/S01E03.mkv"}, true},
		{"Signal and Harbour Lights/Harbour Lights/S01E04.mkv", []string{"Signal and Harbour Lights/Signal/S01E03.mkv"}, true},
		{`Harbour Lights\Season 1\S01E04.mkv`, []string{`Signal\Season 1\S01E03.mkv`}, true},
		{"[Grp] Harbour Lights [BD 1080p]/Disc 1/04.mkv", []string{"[Grp] Das Zeichen [BD 1080p]/Disc 1/03.mkv"}, true},
		{"Harbour Lights Final Season/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Harbour Lights Uncensored/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Harbour Lights/S01E04.mkv", []string{"Signal Dubbed/S01E03.mkv"}, true},
		{"Signal/Season 1/S01E04.mkv", []string{"Harbour Lights/Season 1/S01E03.mkv"}, false},
		{"Das Zeichen (2019)/S01E04.mkv", []string{"Harbour Lights/S01E03.mkv"}, false},
		{"Signal (2019)/S01E04.mkv", []string{"Signal (2019)/S01E03.mkv"}, false},
		{"Harbour Lights/Signal.S01E04.mkv", []string{"Signal/S01E03.mkv"}, false}, // the file's own name goes first
		{"Harbour.Lights.S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},        // and is compared with names of files
		{"Signal/Alt - 04.mkv", []string{"Signal/Specials/S00E01.mkv", "Signal/NCOP/01.mkv"}, false},
		// Anything below the show's folder is the show's.
		{"Signal/Harbour Lights/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Signal/The Harbour/04.mkv", []string{"Signal/The Tides/09.mkv", "Signal/Specials/S00E01.mkv", "Signal/Extras/01.mkv", "Signal/Subs/S01E04.srt"}, false},
		{"Signal/The Harbour/04.mkv", []string{"Signal/Signal.S01E03.mkv"}, false},
		{"Signal/The Harbour/04.mkv", []string{"Harbour Lights/S01E03.mkv", "Signal/S01E05.mkv"}, false},
		{"Signal/The Complete First Season/S01E04.mkv", []string{"Signal/2nd Season/S02E04.mkv"}, false},
		{"Signal/Disc 2/04.mkv", []string{"Signal/Disc 1/03.mkv", "Signal/Extras/interview.mkv"}, false},
		{"Signal/Extended Cut/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Signal/Specials [1080p]/S01E04.mkv", []string{"Signal/Season 2/S02E01.mkv"}, false},
		{"Signal/01/S01E04.mkv", []string{"Signal/Season 2/S02E01.mkv"}, false},
		{"Signal.Complete.Series.S01-S03/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"[Grp] Signal [BD 1080p] S01/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Signal.Staffel.1/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Signal Final Season/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Signal Specials/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Signal S01 1080p/S01E04.mkv", []string{"Signal S02 720p/S02E04.mkv"}, false},
		{"Signal - Origins/S01E04.mkv", []string{"Signal/S01E03.mkv"}, false}, // not told apart
		// Folders that say nothing.
		{"S01E04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Season 1/S01E04.mkv", []string{"Season 2/S02E04.mkv", "Specials/S00E01.mkv", "Signal.S01E03.mkv"}, false},
		{"S01 1080p/S01E04.mkv", []string{"S02 1080p/S02E04.mkv", "Signal.S01E03.mkv"}, false},
		{"2nd Season/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"\u0421\u0435\u0437\u043e\u043d 1/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Staffel 1/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Disc 1/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"BDMV/STREAM/00004.m2ts", []string{"BDMV/STREAM/00003.m2ts"}, false},
		{"Specials/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"ova/04.mkv", []string{"Signal/S01E03.mkv"}, false},
		{"Harbour Lights Specials/S01E04.mkv", []string{"Signal/S01E03.mkv"}, true},
		{"Signal - The Complete Series/Disc 1 (1080p)/04.mkv", []string{"Signal - The Complete Series/Disc 2 (1080p)/09.mkv"}, false},
		{"Signal.S01.1080p.WEB-DL/Extended Cut/S01E04.mkv", []string{"Signal.S01.1080p.WEB-DL/Signal Specials/S00E01.mkv"}, false},
		{"Pack/Harbour Lights/S01E04.mkv", []string{"Pack/Signal/S01E03.mkv", "sample.mkv"}, true},
		{"Harbour Lights/S01E04.mkv", []string{"Signal/cover.jpg"}, false}, // no video
		// The show in the name of a file beside the folder says nothing of the folder.
		{"Harbour Lights/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Harbour Lights/S01E04.mkv", []string{"More/Signal.S01E03.mkv"}, false},
		{"Extras/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Disc 1 (1080p)/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Part 1 (1080p)/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"01-12/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Episodes 1-12/04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"The Complete First Season/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"[Grp] Season 1/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"1. Staffel/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"\u7b2c1\u5b63/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"1080p/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"Extended Cut/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"BDMV/STREAM/00004.m2ts", []string{"Signal.S01E03.mkv"}, false},
		{"\u3010Grp\u3011Signal/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		{"01. Signal/S01E04.mkv", []string{"Signal.S01E03.mkv"}, false},
		// Nothing is known to be the show's.
		{"The Harbour/04.mkv", []string{"The Tides/09.mkv"}, false},
		{"Harbour Lights/S01E04.mkv", []string{"Harbour Lights/S01E03.mkv"}, false},
		{"Harbour Lights/Season 1/S01E04.mkv", []string{"Harbour Lights/Season 2/S02E04.mkv", "Harbour Lights/Extras/interview.mkv"}, false},
	} {
		files := []debrid.KeepFile{file(tc.file)}
		for _, f := range tc.beside {
			files = append(files, file(f))
		}
		if got := namedOtherwise(tc.file, title, core.Release{Name: release, Target: target}, files); got != tc.another {
			t.Errorf("%s beside %q: %t", tc.file, tc.beside, got)
		}
	}
}

// A torrent that is learned to be private after it was sent is recorded and
// remembered as private.
func TestSeasonJobPrivateLater(t *testing.T) {
	w := newSeasonShow(t, 6, 6)
	hash := rankedHash(3)
	j := w.sendTo(4, hash)
	p, _ := keep.ParsePick(j.ResumeRelease)
	p.Private = true // a step of the job saw it so
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET resume_release=? WHERE id=?`, p.Encode(), j.ID))
	j = w.run(w.NewPass(), must(w.Store.Job(t.Context(), j.ID)))
	if p, _ := keep.ParsePick(j.ResumeRelease); j.Status != keep.JobDone || !p.Private {
		t.Fatalf("job %+v", j)
	}
	if e := must(w.Vault.Entry(t.Context(), vault.TorrentKey(hash))); !e.Private {
		t.Error("recorded as public")
	}
}

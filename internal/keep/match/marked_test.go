package match

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A title marked because nothing proves its copy takes the same copy again
// when the next search finds the title's file in it: from the account, with
// nothing added. Until then it keeps the file it had.
func TestMarkedTitleTakesTheHeldCopy(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "one", CredentialFP: "cred", Fingerprint: "a", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "item", State: debrid.ObservedFinished}}},
			Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file("Signal.S01E01.mkv"), file(member)}, nil
			}}}
	}
	story := episode
	story.IDs.TMDB = 5
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := story; return &t, nil }
	s.Search = func(_ context.Context, t *core.Title, _ core.KeepAsker) ([]core.Release, error) {
		r := pack
		r.Target = &core.ReleaseTarget{Season: t.Season, Episode: t.Episode, PackID: "parent"}
		return []core.Release{r}, nil
	}
	run := func(j keep.Job) keep.Binding {
		t.Helper()
		j = leaseJob(t, s, j)
		r := s.NewPass().Run(ctx, j)
		if r.Verdict != runner.Matched || j.Adds != 0 { // the sources have no way to add
			t.Fatalf("%+v", r)
		}
		defer r.Release()
		check(t, r.Publish(ctx, s.Store, j))
		return must(s.Store.Bindings(ctx, j.KeepID))[0]
	}
	before := run(j)
	j = must(s.Store.Job(ctx, j.ID))
	j.Status = keep.JobDone
	must(s.Store.UpdateJob(ctx, j))

	// The key is another episode's now, which the pack has as its first, and
	// the kept one is nowhere.
	story.Episode, story.IDs.TMDB = 1, 77
	db, _ := testDBs.Load(s.Store)
	must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=1`))
	b := must(s.Store.Bindings(ctx, j.KeepID))[0]
	if b.HoldID != before.HoldID || b.FilePath != before.FilePath {
		t.Fatalf("%+v", b)
	}
	// The owner presses Search.
	service, owner := keep.Service{Store: s.Store, StoredTitle: s.Title}, keep.Principal{ID: 1, Owner: true}
	if _, err := service.Act(ctx, owner, episode.Key, keep.ActionRetry); !errors.Is(err, keep.ErrNotEligible) {
		t.Errorf("retry: %v", err)
	}
	must(service.Act(ctx, owner, episode.Key, keep.ActionSearch))
	jobs := must(s.Store.Jobs(ctx, j.KeepID))
	i := slices.IndexFunc(jobs, func(j keep.Job) bool { return j.Status == keep.JobQueued })
	if i < 0 {
		t.Fatalf("no job waits: %+v", jobs)
	}
	after := run(jobs[i])
	if after.HoldID != before.HoldID || after.FilePath != "Signal.S01E01.mkv" {
		t.Errorf("bound %+v, before %+v", after, before)
	}
}

// The key has become another episode's since the title was kept, under the
// same number. No job works for it, on none of its ways: not a search, not one
// that holds the answer already, not a pick, not a selection that waits. The
// row stays what it was, and once its episode is at the key again the job goes
// on.
func TestJobOfAnotherEpisode(t *testing.T) {
	ctx := t.Context()
	kept, other := episode, episode
	kept.IDs.TMDB, other.IDs.TMDB = 50, 99
	for _, way := range []string{"search", "cached answer", "pick", "pick of a row that does not know", "selection"} {
		t.Run(way, func(t *testing.T) {
			s, j := fixture(t)
			v, _ := testDBs.Load(s.Store)
			db := v.(*sql.DB)
			must(db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:50'`))
			now := kept
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := now; return &t, nil }
			searches := 0
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				searches++
				return []core.Release{pack}, nil
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory {
				return []debrid.KeepInventory{{ProviderID: "one", CredentialFP: "cred", Fingerprint: "a", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "item", State: debrid.ObservedFinished}}},
					Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return []debrid.KeepFile{file(member)}, nil
					}}}
			}
			s.ResumeSelection = func(context.Context, string, debrid.KeepResume) error {
				t.Error("a selection is sent")
				return nil
			}
			j = leaseJob(t, s, j)
			switch way {
			case "pick":
				j.Reason, j.ResumeRelease = keep.ReasonPicked, keep.Pick{Version: 1, Source: "s", Release: pack.ID, Content: fixtureHash, Target: "{}", Name: pack.Name}.Encode()
			case "pick of a row that does not know":
				must(db.ExecContext(ctx, `UPDATE keep_bindings SET story=''`))
				j.Reason, j.ResumeRelease = keep.ReasonPicked, keep.Pick{Version: 1, Source: "s", Release: pack.ID, Content: fixtureHash, Target: "{}", Name: pack.Name, Episode: "tmdb:50"}.Encode()
			case "selection":
				j.Adds = 1
				must(db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,charged,authorized_at,read_at,updated_at) VALUES('d','one','realdebrid','a','cred',?,'add',?,?,?,'l','i','n','resume-ready',1,1,1,1)`,
					fixtureHash, j.ID, j.KeepID, int64(j.TitleKey)))
			}
			p := s.NewPass()
			if way == "cached answer" {
				r := p.Run(ctx, j)
				if r.Verdict != runner.Matched {
					t.Fatalf("%+v", r)
				}
				r.Release()
				searches = 0
			}
			now = other
			r := p.Run(ctx, j)
			if r.Verdict != runner.Renumbered || r.Publish != nil || r.Settle != nil || r.Err != nil || searches != 0 {
				t.Fatalf("%+v after %d searches", r, searches)
			}
			var story string
			var hold int64
			check(t, db.QueryRowContext(ctx, `SELECT story,COALESCE(hold_id,0) FROM keep_bindings`).Scan(&story, &hold))
			if story != "tmdb:50" && way != "pick of a row that does not know" || hold != 0 {
				t.Errorf("about %q with copy %d", story, hold)
			}
			if way != "search" {
				return
			}
			now = kept
			r = p.Run(ctx, j)
			if r.Verdict != runner.Matched {
				t.Fatalf("%+v", r)
			}
			defer r.Release()
			// The row is for another by the time the file is bound: what was
			// judged for the one is no copy of the other.
			must(db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:99'`))
			if err := r.Publish(ctx, s.Store, j); !errors.Is(err, keep.ErrStale) {
				t.Errorf("bound for another: %v", err)
			}
			must(db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:50'`))
			check(t, r.Publish(ctx, s.Store, j))
			check(t, db.QueryRowContext(ctx, `SELECT story,COALESCE(hold_id,0) FROM keep_bindings`).Scan(&story, &hold))
			if story != "tmdb:50" || hold == 0 {
				t.Errorf("about %q with copy %d", story, hold)
			}
		})
	}
}

// The only file that a marked title's release has for its number is the one the
// title was marked with. No job binds it or adds its release, also if that has
// left the account: a search goes on to the next one, whatever an answer from
// before the mark says, and a pick of it ends.
func TestMarkedTitleLeavesItsFile(t *testing.T) {
	ctx := t.Context()
	next, items := pack, map[string][]debrid.KeepItem(nil)
	next.ID, next.InfoHash, next.Name = "next", "89abcdef0123456789abcdef0123456789abcdef", "Signal.S01.2160p"
	for _, tc := range []struct {
		name    string
		rows    []core.Release
		pick    bool
		lost    bool
		sent    []string
		verdict runner.Verdict
		order   bool // the show is in another provider's order: nobody can tell who it is
	}{
		{"another release", []core.Release{pack, next}, false, false, []string{"next"}, runner.AddsOff, false},
		{"another release, the copy is lost", []core.Release{pack, next}, false, true, []string{"next"}, runner.AddsOff, false},
		{"no other release", []core.Release{pack}, false, false, nil, runner.Exhausted, false},
		{"no other release, the copy is lost", []core.Release{pack}, false, true, nil, runner.Exhausted, false},
		{"picked", []core.Release{pack, next}, true, false, nil, runner.Exhausted, false},
		{"picked, the copy is lost", []core.Release{pack, next}, true, true, nil, runner.Exhausted, false},
		{"another order", []core.Release{pack}, false, false, nil, runner.Exhausted, true},
		{"picked in another order", []core.Release{pack, next}, true, false, nil, runner.Matched, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := fixture(t)
			s.Inventories = func(context.Context) []debrid.KeepInventory {
				return []debrid.KeepInventory{{ProviderID: "one", CredentialFP: "cred", Fingerprint: "a", Items: items,
					Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return []debrid.KeepFile{file(member)}, nil
					}}}
			}
			items = map[string][]debrid.KeepItem{fixtureHash: {{ID: "item", State: debrid.ObservedFinished}}}
			story := episode
			story.IDs.TMDB = 5
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := story; return &t, nil }
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return tc.rows, nil }
			var sent []string
			s.InstallID = "i"
			s.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
				return debrid.KeepClaim{}, false, nil
			}
			s.Add = func(_ context.Context, _ string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				sent = append(sent, q.Release.ID)
				return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
			}
			j = leaseJob(t, s, j)
			p := s.NewPass()
			r := p.Run(ctx, j)
			if r.Verdict != runner.Matched {
				t.Fatalf("%+v", r)
			}
			check(t, r.Publish(ctx, s.Store, j))
			r.Release()

			story.IDs.TMDB = 77 // another episode under the same number
			who := "tmdb:77"
			if tc.order {
				story.EpisodeOrder, story.IDs.TVDB, who = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}, 77, "tvdb:77"
			}
			db, _ := testDBs.Load(s.Store)
			must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=1`))
			j.BindingRevision = must(s.Store.Bindings(ctx, j.KeepID))[0].Revision
			if tc.pick {
				j.Reason, j.ResumeRelease = keep.ReasonPicked, keep.Pick{Version: 1, Source: "idx", Release: pack.ID, Content: fixtureHash, Target: keep.TargetKeyOf(pack.Target), Name: pack.Name, Episode: who}.Encode()
			}
			if tc.lost {
				items, p = nil, s.NewPass()
			}
			if tc.verdict == runner.Matched { // which is to be written down
				must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_jobs SET status='done'`))
				j = leaseJob(t, s, must(s.Store.AddJob(ctx, keep.Job{KeepID: j.KeepID, TitleKey: j.TitleKey, Kind: keep.JobAdd, Reason: j.Reason, ResumeRelease: j.ResumeRelease})))
			}
			r = p.Run(ctx, j)
			if r.Release != nil {
				r.Release()
			}
			if tc.verdict == runner.Matched {
				if r.Verdict != runner.Matched || r.Publish == nil || len(sent) != 0 {
					t.Fatalf("%+v, sent %q", r, sent)
				}
				check(t, r.Publish(ctx, s.Store, j))
				if about, marked, err := s.Store.About(ctx, j.KeepID, j.TitleKey); err != nil || marked || about.By != core.MetadataTVDB || about.ID != 77 {
					t.Errorf("kept for %+v, marked %t, %v", about, marked, err)
				}
				return
			}
			if !slices.Contains(r.Attempts, keep.Attempt{ReleaseID: pack.ID, Outcome: keep.WrongFile, Content: fixtureHash}) {
				t.Errorf("nothing says why: %+v", r.Attempts)
			}
			if r.Verdict != tc.verdict || r.Err != nil || r.Publish != nil || r.Settle != nil || !slices.Equal(sent, tc.sent) {
				t.Errorf("%+v, sent %q", r, sent)
			}
		})
	}
}

// What a job compares with its title's episode is what it searches for: the
// catalogue is read once, also when it changes meanwhile.
func TestJobReadsItsTitleOnce(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	db, _ := testDBs.Load(s.Store)
	must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:50'`))
	reads := 0
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) {
		t := episode
		t.IDs.TMDB = 50
		if reads++; reads > 1 {
			t.IDs.TMDB = 99
		}
		return &t, nil
	}
	var searched []int64
	s.Search = func(_ context.Context, t *core.Title, _ core.KeepAsker) ([]core.Release, error) {
		searched = append(searched, t.IDs.TMDB)
		return nil, nil
	}
	s.NewPass().Run(ctx, leaseJob(t, s, j))
	if reads != 1 || !slices.Equal(searched, []int64{50}) {
		t.Errorf("%d reads, searched for %v", reads, searched)
	}
}

// A marked title's own torrent, seen on the account it was on or on another
// one, which can name its folder and its files' case differently. It is used
// only where it is held with another file for the title. Everywhere else a
// search goes on to the next release at once and a pick of it ends: it is not
// added, not waited for and not asked for again. The accounts are other ones
// than when the pass began.
func TestMarkedTorrentOnTheAccounts(t *testing.T) {
	ctx := t.Context()
	next := pack
	next.ID, next.InfoHash, next.Name = "next", "89abcdef0123456789abcdef0123456789abcdef", "Signal.S01.2160p"
	broken := errors.New("no answer")
	for _, account := range []string{"a", "b"} {
		for _, spelling := range []struct{ was, is string }{
			{member, member},
			{"Signal.S01/" + member, member},
			{member, "Signal.S01/" + member},
			{"Signal.S01/" + member, "signal.s01/signal.s01e02.MKV"},
		} {
			for _, state := range []string{"held", "pending", "absent", "details fail", "another file", "another file, and pending", "held, and an account fails"} {
				for _, picks := range []bool{false, true} {
					name := account + " " + spelling.was + " as " + spelling.is + ", " + state
					if picks {
						name += ", picked"
					}
					s, j := fixture(t)
					story, generation := episode, 0
					story.IDs.TMDB = 5
					files := []debrid.KeepFile{file(spelling.was)}
					var detail error
					accounts := []debrid.KeepInventory{{ProviderID: "a", Fingerprint: "a", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "item", State: debrid.ObservedFinished}}}}}
					s.Inventories = func(context.Context) []debrid.KeepInventory {
						read, out := generation, slices.Clone(accounts)
						for i := range out {
							out[i].CredentialFP = "cred"
							out[i].Current = func() bool { return read == generation }
							out[i].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return files, detail }
						}
						return out
					}
					s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := story; return &t, nil }
					s.Search = func(_ context.Context, t *core.Title, _ core.KeepAsker) ([]core.Release, error) {
						rows := []core.Release{pack, next}
						for i := range rows {
							rows[i].Target = &core.ReleaseTarget{Season: 1, Episode: t.Episode, PackID: "parent"}
						}
						return rows, nil
					}
					var sent []string
					s.InstallID = "i"
					s.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
						return debrid.KeepClaim{}, false, nil
					}
					s.Add = func(_ context.Context, _ string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
						sent = append(sent, q.Release.ID)
						return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
					}
					j = leaseJob(t, s, j)
					p := s.NewPass()
					r := p.Run(ctx, j)
					if r.Verdict != runner.Matched {
						t.Fatalf("%s: %+v", name, r)
					}
					check(t, r.Publish(ctx, s.Store, j))
					r.Release()
					db, _ := testDBs.Load(s.Store)
					must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=1`))
					j.BindingRevision = must(s.Store.Bindings(ctx, j.KeepID))[0].Revision
					must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_jobs SET binding_revision=?`, j.BindingRevision))

					story.IDs.TMDB = 77
					generation++
					files = []debrid.KeepFile{file(spelling.is)}
					item := []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
					accounts = []debrid.KeepInventory{{ProviderID: account, Fingerprint: account, Items: map[string][]debrid.KeepItem{fixtureHash: item}}}
					verdict, adds := runner.AddsOff, []string{"next"}
					if picks {
						verdict, adds = runner.Exhausted, nil
					}
					switch state {
					case "pending":
						item[0].State = debrid.ObservedTransfer
					case "absent":
						accounts[0].Items = nil
					case "details fail":
						detail = broken
					case "another file, and pending":
						accounts = append(accounts, debrid.KeepInventory{ProviderID: "c", Fingerprint: "c", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "item", State: debrid.ObservedTransfer}}}})
						fallthrough
					case "another file":
						story.Episode = 1
						files = append(files, file("Signal.S01/Signal.S01E01.mkv"))
						verdict, adds = runner.Matched, nil
					case "held, and an account fails":
						accounts = append(accounts, debrid.KeepInventory{ProviderID: "c", Fingerprint: "c", Err: broken})
						verdict, adds = runner.AccountUnreadable, nil
					}
					if picks {
						target := &core.ReleaseTarget{Season: 1, Episode: story.Episode, PackID: "parent"}
						j.Reason, j.ResumeRelease = keep.ReasonPicked, keep.Pick{Version: 1, Source: "idx", Release: pack.ID, Content: fixtureHash, Target: keep.TargetKeyOf(target), Name: pack.Name, Episode: "tmdb:77"}.Encode()
					}
					r = p.Run(ctx, j)
					if r.Verdict != verdict || (r.Err != nil) != (verdict == runner.AccountUnreadable) || !slices.Equal(sent, adds) {
						t.Errorf("%s: %+v, sent %q", name, r, sent)
					}
					if verdict == runner.Matched && r.Publish != nil {
						check(t, r.Publish(ctx, s.Store, j))
						if b := must(s.Store.Bindings(ctx, j.KeepID))[0]; b.FilePath != "Signal.S01/Signal.S01E01.mkv" {
							t.Errorf("%s: bound to %s", name, b.FilePath)
						}
					}
					if r.Release != nil {
						r.Release()
					}
				}
			}
		}
	}
}

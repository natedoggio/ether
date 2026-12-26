package keep

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// lossesOf has the store know its providers, whose set is then *set.
func (p *posts) lossesOf(set *string) {
	nameTables(p.t, p.db)
	p.s.IndexList(func() ListAccounts { return ListAccounts{Configured: map[string]string{UsenetProvider: *set}} })
	p.s.SetRepairs(noAdds)
}

// miss has the file asked for twice, an hour apart, and be missing both times.
func (p *posts) miss(key vault.Key, file, set string) {
	p.t.Helper()
	for i := range 2 {
		if i > 0 {
			p.clock.db = p.clock.db.Add(time.Hour)
		}
		p.look(key, file, set, NZBResult{Answer: NZBGone, Whole: true, Article: &NZBArticle{ID: "x"}})
	}
}

func (p *posts) look(key vault.Key, file, set string, r NZBResult) {
	p.t.Helper()
	found := must(p.s.nzbChecks(p.t.Context(), nzbSelect+` AND h.vault_key=? AND r.item_id=? ORDER BY r.checked_at DESC`, key, NZBItem(file)))
	if len(found) == 0 {
		p.t.Fatal("none of", file)
	}
	check(p.t, p.s.WriteNZBCheck(p.t.Context(), found[0], set, r, 1))
}

// told is what the history says of a title, the latest first.
func (p *posts) told(k Keep) (out []string) {
	p.t.Helper()
	check(p.t, p.s.each(p.t.Context(), `SELECT event,result FROM keep_history WHERE title_key=? ORDER BY id DESC`, func(rows *sql.Rows) error {
		var event, result string
		err := rows.Scan(&event, &result)
		out = append(out, strings.TrimSpace(event+" "+result))
		return err
	}, k.TitleKey))
	return out
}

// A file whose articles are gone is a loss of its title and of no other of the
// posting. The title goes on with another release, and never with this one.
func TestNZBLost(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	set := "s"
	p.lossesOf(&set)
	key, films := p.keep("s", "a.mkv", "b.mkv")
	film := films[0]
	p.look(key, "a.mkv", "s", NZBResult{Answer: NZBGone, Whole: true})
	wantLosses(t, p.s, "missing once", "")
	p.clock.db = p.clock.db.Add(time.Hour)
	p.look(key, "a.mkv", "s", NZBResult{Answer: NZBGone, Whole: true})
	wantLosses(t, p.s, "missing twice", "1 articles due")
	if got := repairs(t, p.s, p.db); len(got) != 0 {
		t.Fatal("put back", got)
	}
	wantLosses(t, p.s, "going on", "1 articles work")
	j := atWork(t, p.s, film.ID)
	if j.Kind != JobPutBack || j.ResumeRelease != "" || !Spent(j.Attempts, string(key), "") || !must(p.s.RepairClaimed(ctx, j, false)) {
		t.Fatalf("%+v", j)
	}
	p.state(film, "s", "not-held/looking-another")
	p.state(films[1], "s", "ready")
	if got := p.told(film); !slices.Contains(got, "lost") || !slices.Contains(got, "repair-another articles-missing") {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		file, set string
		later     time.Duration
		want      bool
	}{{"a.mkv", "s", 0, true}, {"b.mkv", "s", 0, false}, {"a.mkv", "o", 0, false}, {"a.mkv", "s", 7 * 24 * time.Hour, false}} {
		now := p.clock.db
		p.clock.db = now.Add(tc.later)
		if lost, here, err := p.s.LostNZB(ctx, key, tc.file, tc.set); err != nil || here != tc.want || lost != (tc.file == "a.mkv") {
			t.Errorf("%+v: lost %v, here %v, %v", tc, lost, here, err)
		}
		p.clock.db = now
	}
	tx := must(p.db.BeginTx(ctx, nil))
	files := must(p.s.NZBFiles(ctx, tx, key))
	check(t, tx.Rollback())
	if !slices.Equal(files, []string{"b.mkv"}) {
		t.Fatal("the vault goes on describing", files)
	}

	// It is there again before anything has replaced it.
	p.clock.db = p.clock.db.Add(7 * 24 * time.Hour)
	p.look(key, "a.mkv", "s", NZBResult{Answer: NZBThere, Whole: true})
	repairs(t, p.s, p.db)
	wantLosses(t, p.s, "there again", "1 articles ended:back")
	if got := p.told(film); !slices.Contains(got, "found-again") {
		t.Fatal(got)
	}
	must(p.s.UpdateJob(ctx, must(p.s.Job(ctx, j.ID)).with(JobCancelled)))
	p.state(film, "s", "ready")

	// Lost on other providers than it was found on. The history says so too.
	set = "o"
	told := len(p.told(film))
	p.miss(key, "a.mkv", "o")
	if got := p.told(film); len(got) != told+1 || !slices.Contains(got[:1], "lost") {
		t.Fatal(got)
	}
	repairs(t, p.s, p.db)

	// Another one takes its place, and the first is asked for no more.
	other, _ := p.keep("o", "c.mkv")
	must(p.s.UpdateJob(ctx, atWork(t, p.s, film.ID).with(JobDone)))
	p.publish(film, other, "c.mkv", "o")
	repairs(t, p.s, p.db)
	wantLosses(t, p.s, "replaced", "1 articles ended:back, 1 articles ended:back")
	if found := must(p.s.nzbChecks(ctx, nzbSelect+` AND r.item_id=?`, NZBItem("a.mkv"))); len(found) != 0 {
		t.Fatal("still asked for")
	}
}

func (j Job) with(status JobStatus) Job {
	j.Status = status
	return j
}

// A strict pin of the NZB that was lost waits for its owner, as a pick does. One of any
// other release has the title go on with that.
func TestNZBLostAndPinned(t *testing.T) {
	for _, tc := range []struct{ name, id, want string }{
		{"the lost one", "", "1 articles articles-missing"},
		{"another NZB", "n", "1 articles work"},
	} {
		ctx, p := t.Context(), newPosts(t)
		set := "s"
		p.lossesOf(&set)
		key, films := p.keep("s", "a.mkv")
		id := cmp.Or(tc.id, must(p.s.Bindings(ctx, films[0].ID))[0].ReleaseID)
		must(p.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,?,?,1)`, films[0].TitleKey, id, string(must(json.Marshal(core.Release{ID: id})))))
		p.miss(key, "a.mkv", "s")
		repairs(t, p.s, p.db)
		wantLosses(t, p.s, tc.name, tc.want)
	}
}

// The third loss in a month is told, and goes on a day later. A pick by hand waits
// for its owner. Ten releases in six hours are begun.
func TestNZBLostOften(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	set := "s"
	p.lossesOf(&set)
	key, films := p.keep("s", "a.mkv", "b.mkv")
	for i := range 2 {
		must(p.db.ExecContext(ctx, `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,ended,why) VALUES(?,1,' usenet','articles',?,1,1,'replaced')`, films[0].ID, ms(p.clock.db.Add(-time.Duration(i+1)*24*time.Hour))))
	}
	must(p.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by='pick' WHERE keep_id=?`, films[1].ID))
	p.miss(key, "a.mkv", "s")
	p.look(key, "b.mkv", "s", NZBResult{Answer: NZBGone, Whole: true})
	p.clock.db = p.clock.db.Add(time.Hour)
	p.look(key, "b.mkv", "s", NZBResult{Answer: NZBGone, Whole: true})
	repairs(t, p.s, p.db)
	first := "1 articles ended:replaced, 1 articles ended:replaced, "
	wantLosses(t, p.s, "the third", first+"1 articles once-a-day, 2 articles articles-missing")
	for i, want := range []string{"removed-repeatedly", "gone-from-account"} {
		if got := p.row(films[i], "s"); got.Warning != want || got.Loss == nil {
			t.Errorf("film %d warns of %q, %s", i+1, got.Warning, got.State)
		}
	}
	p.clock.db = p.clock.db.Add(23 * time.Hour)
	repairs(t, p.s, p.db)
	wantLosses(t, p.s, "a day later", first+"1 articles work, 2 articles articles-missing")

	p = newPosts(t)
	p.lossesOf(&set)
	var keys []vault.Key
	for range 11 {
		key, _ := p.keep("s", "f.mkv")
		keys = append(keys, key)
	}
	for range 2 {
		for _, key := range keys {
			p.look(key, "f.mkv", "s", NZBResult{Answer: NZBGone, Whole: true})
		}
		p.clock.db = p.clock.db.Add(time.Hour)
	}
	repairs(t, p.s, p.db)
	if got := losses(t, p.s); strings.Count(got, "work") != 10 || strings.Count(got, "due") != 1 {
		t.Fatal(got)
	}
	p.clock.db = p.clock.db.Add(6 * time.Hour)
	repairs(t, p.s, p.db)
	if got := losses(t, p.s); strings.Count(got, "work") != 11 {
		t.Fatal(got)
	}
}

// With debrid and Usenet one search is made for all that a season lost. What it does
// not bring has a job of its own then, which may take an NZB.
func TestSeasonThenItsOwnJob(t *testing.T) {
	h := newHousehold(t)
	nameTables(t, h.db)
	h.packLost(6, 1)
	h.files = func(release string, e core.ListedEpisode) bool {
		return release == "q" && e.Episode < 6 || e.Episode == 1
	}
	h.offers = func(core.ListedEpisode) string { return "q:2*" }
	h.s.IndexList(func() ListAccounts {
		return ListAccounts{Configured: map[string]string{"rd": "cred", UsenetProvider: "set"}}
	})
	searches, sent := len(h.searches), len(h.sent)
	repairs(t, h.s, h.db)
	if got := losses(t, h.s); strings.Count(got, "gone another") != 5 {
		t.Fatal(got)
	}
	h.clock.db = h.clock.db.Add(time.Hour)
	h.clock.t = h.clock.db
	repairs(t, h.s, h.db)
	if got := losses(t, h.s); strings.Count(got, "gone another") != 5 {
		t.Fatal("before the season has searched:", got)
	}
	h.work()
	if got := h.sent[sent:]; len(h.searches) != searches+1 || !slices.Equal(got, []string{"q"}) {
		t.Fatalf("%d searches, sent %v, waits for %q", len(h.searches)-searches, got, h.waits(1, 1))
	}
	h.clock.db = h.clock.db.Add(time.Hour)
	h.clock.t = h.clock.db
	repairs(t, h.s, h.db)
	if got := losses(t, h.s); strings.Count(got, "ended:") != 4 || strings.Count(got, "work") != 1 {
		t.Fatalf("%s, the season waits for %q", got, h.waits(1, 1))
	}
	if j := atWork(t, h.s, h.of(1, 1, 6).ID); j.Kind != JobPutBack || j.ResumeRelease != "" {
		t.Fatalf("%+v", j)
	}
	if h.work(); len(h.sent) != sent+1 || len(h.searches) != searches+1 {
		t.Fatal("the season works beside it")
	}
}

// Where there is nothing but Usenet, a lost episode has a job of its own at once.
// While that rests its season's turn may get it a torrent, and never both at a time.
func TestSeasonAfterItsOwnJob(t *testing.T) {
	h := newHousehold(t)
	ctx := t.Context()
	nameTables(t, h.db)
	h.packLost(3, 0)
	h.offers = func(core.ListedEpisode) string { return "q:2*" }
	h.s.IndexList(func() ListAccounts { return ListAccounts{Configured: map[string]string{UsenetProvider: "set"}} })
	sent := len(h.sent)
	repairs(t, h.s, h.db)
	if got := losses(t, h.s); strings.Count(got, "work") != 3 {
		t.Fatal(got)
	}
	if h.work(); len(h.sent) != sent {
		t.Fatal("the season works beside them:", h.sent[sent:])
	}
	first := h.of(1, 1, 1)
	j := atWork(t, h.s, first.ID).with(JobFailed)
	j.Outcome = JobExhausted
	must(h.s.UpdateJob(ctx, j))
	repairs(t, h.s, h.db)
	if got := losses(t, h.s); strings.Count(got, "work") != 2 || strings.Count(got, "another") != 1 {
		t.Fatal(got)
	}
	if lead := h.lead(); lead.KeepID != first.ID || !must(h.s.RepairClaimed(ctx, lead, false)) {
		t.Fatalf("%+v", lead)
	}
	// The season is at it when the title's own turn comes round again.
	h.clock.db = h.clock.db.Add(missesRest)
	h.clock.t = h.clock.db
	repairs(t, h.s, h.db)
	if got := must(h.s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND status IN `+activeStatus, first.ID)); len(got) != 1 || got[0].Kind != JobSeason {
		t.Fatalf("%+v", got)
	}
}

// A season that no source can be asked for does not hold up the episode's own job,
// though an account takes adds.
func TestSeasonWithoutASource(t *testing.T) {
	for _, off := range []bool{true, false} { // none is on, or none that is can be asked
		h := newHousehold(t)
		nameTables(t, h.db)
		h.packLost(3, 0)
		h.s.IndexList(func() ListAccounts {
			return ListAccounts{Configured: map[string]string{"rd": "cred", UsenetProvider: "set"}}
		})
		if h.answer = core.SourceUnused; off {
			h.sources(func() bool { return false })
		}
		sent := len(h.sent)
		repairs(t, h.s, h.db)
		if off != (strings.Count(losses(t, h.s), "work") == 3) { // else that takes a search to know
			t.Fatalf("no source is on %v: %s", off, losses(t, h.s))
		}
		h.work()
		if !off && h.waits(1, 1) != SeasonWaitsNoSource {
			t.Fatalf("the season waits for %q", h.waits(1, 1))
		}
		h.clock.db = h.clock.db.Add(time.Hour)
		h.clock.t = h.clock.db
		repairs(t, h.s, h.db)
		if got := losses(t, h.s); strings.Count(got, "work") != 3 || len(h.sent) != sent {
			t.Errorf("no source is on %v: %s, sent %v", off, got, h.sent[sent:])
		}
	}
}

// A lost episode has a job of its own, which may take an NZB, once its season found nothing
// for it, while the sources of that can only be asked later, or where no account takes adds.
// If its profile may take none, the season alone sees to it, whatever others of the household
// may use, and the loss is looked at again a day later, not each hour for such a job.
func TestLostEpisodeThatMayTakeNZBs(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  RepairEnv
	}{{name: "nothing found"}, {name: "later"}, {"no adds", noAdds}} {
		for _, nzbs := range []bool{true, false} {
			h := newHousehold(t)
			nameTables(t, h.db)
			h.packLost(3, 0)
			h.s.SetRepairs(tc.env)
			h.s.SetUsenetSources(func(string) bool { return nzbs })
			h.s.IndexList(func() ListAccounts {
				return ListAccounts{Configured: map[string]string{"rd": "cred", UsenetProvider: "set"}}
			})
			h.offers = func(core.ListedEpisode) string { return "" }
			if tc.name == "later" {
				h.answer = core.SourceHeld
			}
			repairs(t, h.s, h.db)
			h.work()
			h.clock.db = h.clock.db.Add(time.Hour)
			h.clock.t = h.clock.db
			if tc.name == "later" {
				must(h.db.ExecContext(t.Context(), `UPDATE keep_season_candidates SET unasked_until=?`, ms(h.clock.db.Add(5*time.Hour))))
			}
			must(h.db.ExecContext(t.Context(), `UPDATE keep_losses SET due=0 WHERE due>0`))
			repairs(t, h.s, h.db)
			if got := losses(t, h.s); strings.Count(got, "work") != map[bool]int{true: 3}[nzbs] {
				t.Errorf("%s, may take NZBs %v: %s", tc.name, nzbs, got)
			}
			if next := must(h.s.NextLoss(t.Context())); !nzbs && !next.Equal(h.clock.db.Add(lossRest)) {
				t.Errorf("%s: looked at again at %v, now it is %v", tc.name, next, h.clock.db)
			}
		}
	}
}

// A lost episode whose profile has no source of torrents has its own job at once, which may
// take an NZB, also where others of its season have one. For those the season goes first.
func TestLostEpisodeWithoutASourceOfItsOwn(t *testing.T) {
	for _, tc := range []struct {
		without []int // the episodes, one of a person's or all
		own     int   // the jobs of their own
	}{{[]int{1, 2, 3}, 3}, {[]int{2}, 1}} {
		h := newHousehold(t)
		nameTables(t, h.db)
		h.packLost(3, 0)
		h.offers = func(core.ListedEpisode) string { return "q:2*" }
		h.without = map[string]bool{"only Usenet": true}
		if n := tc.without[0]; tc.own == 1 {
			h.set(1, n, "only Usenet")
		} else {
			h.set(1, 0, "only Usenet")
		}
		h.s.IndexList(func() ListAccounts {
			return ListAccounts{Configured: map[string]string{"rd": "cred", UsenetProvider: "set"}}
		})
		searches := len(h.searches)
		repairs(t, h.s, h.db)
		if got := losses(t, h.s); strings.Count(got, "work") != tc.own { // before the season was looked at
			t.Errorf("without a source %v: at first %s", tc.without, got)
		}
		for range 2 {
			h.work()
			h.clock.db = h.clock.db.Add(time.Hour)
			h.clock.t = h.clock.db
			repairs(t, h.s, h.db)
		}
		if got := losses(t, h.s); strings.Count(got, "work") != tc.own || strings.Count(got, "ended:") != 3-tc.own || len(h.searches)-searches != min(1, 3-tc.own) {
			t.Errorf("without a source %v: %s, %d searches", tc.without, got, len(h.searches)-searches)
		}
		for _, n := range tc.without {
			if j := atWork(t, h.s, h.of(1, 1, n).ID); j.Kind != JobPutBack {
				t.Errorf("episode %d: %+v", n, j)
			}
		}
	}
}

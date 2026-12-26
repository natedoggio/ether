package runner_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// oneTitle is a household without Usenet that keeps one film in two versions, with these profiles
// (crowdVersion). has says which releases there are.
func oneTitle(t *testing.T, first, further int, has func(source, release string) bool) (*crowd, core.RatingKey) {
	t.Helper()
	c := newCrowd(t, 1)
	for seed := uint64(2); c.usenet; seed++ {
		c = newCrowd(t, seed)
	}
	key := c.titles[0]
	for _, title := range c.titles {
		c.forget(title)
	}
	c.titles, c.many[key], c.calm = []core.RatingKey{key}, 2, true
	c.house[0], c.house[1] = first, further
	for _, s := range c.sources {
		for id := range s.rows {
			s.rows[id] = has(s.ID, id)
		}
	}
	return c, key
}

// lastTry is such a household with one try for each version. What a lists is refused, and what b
// lists is loaded for hours.
func lastTry(t *testing.T, sources string) (*crowd, core.RatingKey) {
	t.Helper()
	c, key := oneTitle(t, 0, 6, func(source, release string) bool {
		return strings.Contains(sources, source) && strings.Contains(release, "-1080-0")
	})
	c.loads = func(r core.Release) time.Duration {
		if r.IndexerID == "a" {
			return 0
		}
		return 4 * time.Hour
	}
	c.st.SetTries(func() int { return 1 }, nil)
	_, err := c.service.Keep(t.Context(), crowdOwner, key)
	check(t, err)
	return c, key
}

// goesOn has the leader work, one turn each time.
func (c *crowd) goesOn(turns int, each time.Duration) {
	c.Helper()
	for range turns {
		check(c.T, c.turn(c.Context()))
		c.now = c.now.Add(each)
	}
}

// While the add of a job is open it asks no source, also when the last try is on its way and its
// job has its turn by the clock, before the account was read for it.
func TestNoSearchWhileTheLastTryLoads(t *testing.T) {
	c, key := lastTry(t, "b")
	late := false
	turn := runner.LedTermAt(c.run, "node", func(what string) {
		if late && what == "walk" {
			c.now = c.now.Add(2 * time.Millisecond) // the job is due since the account was read
		}
	})
	check(t, turn(t.Context()))
	first := func() (at time.Time) { return c.versions(key)[0].job.WaitUntil }
	if j := c.versions(key)[0].job; j.Adds != 1 || j.TriesLeft(0) || c.searches != 1 {
		t.Fatalf("job %+v, %d searches\n%s", j, c.searches, strings.Join(c.trace, "\n"))
	}
	for began := c.now; first().Sub(began) < time.Hour; { // until the answer of the round holds no more
		c.now = first()
		check(t, turn(t.Context()))
	}
	late, c.now = true, first().Add(-time.Millisecond)
	stepped := c.seq
	if check(t, turn(t.Context())); c.seq == stepped || c.searches != 1 {
		t.Errorf("a step: %t, %d searches\n%s", c.seq != stepped, c.searches, strings.Join(c.trace, "\n"))
	}
}

// A person keeps a title while the leader is at it for a list, and has sent an add. The step has no
// say any more, and the job goes on as that person's: it follows that add, and knows what was
// refused before it. Nothing is sent twice, and nobody is asked again.
func TestKeptWhileTheAddOfAListIsSent(t *testing.T) {
	c, key := oneTitle(t, 0, 0, func(source, release string) bool { return strings.Contains(release, "-1080-0") })
	c.many[key] = 1
	var sent []string
	var was keep.Job
	asked := 0
	c.loads = func(r core.Release) time.Duration {
		if sent = append(sent, r.InfoHash); len(sent) == 1 {
			return 0
		}
		if len(sent) == 2 {
			was, asked = c.versions(key)[0].job, c.searches
			_, err := c.service.Keep(t.Context(), crowdOwner, key)
			check(t, err)
		}
		return 20 * time.Minute
	}
	c.lists(key, true)
	c.goesOn(3, time.Second)
	v := c.versions(key)[0]
	if len(sent) != 2 || sent[0] == sent[1] || was.Status != keep.JobRunning || v.job.ID != was.ID || v.rank != 0 || v.job.Status == keep.JobRunning {
		t.Errorf("sent %d, the job was %s, and is %s, of rank %d\n%s", len(sent), crowdJob(was), crowdJob(v.job), v.rank, strings.Join(c.trace, "\n"))
	}
	if !keep.Spent(v.job.Attempts, "", sent[0]) {
		t.Errorf("it does not know what was refused: %+v", v.job.Attempts)
	}
	c.goesOn(60, time.Minute)
	if v = c.versions(key)[0]; len(sent) != 2 || c.searches != asked || v.hold != sent[1] {
		t.Errorf("sent %d, %d more searches, it has %.8s\n%s", len(sent), c.searches-asked, v.hold, strings.Join(c.trace, "\n"))
	}
}

// The first version has used its only try before the other one adds what is right for both. It is
// over then, and has that copy too once it is there, for whoever leads: nobody is asked for it, and
// nothing more is sent.
func TestCopyOfAnotherVersionAfterTheLastTry(t *testing.T) {
	c, key := lastTry(t, "ab")
	c.goesOn(3, time.Minute)
	if v := c.versions(key); v[0].job.ID != 0 || v[0].hold != "" || v[1].job.ID == 0 {
		t.Fatalf("before it is there: %+v\n%s", v, strings.Join(c.trace, "\n"))
	}
	c.now = c.now.Add(4 * time.Hour)
	c.turn = runner.LedTerm(c.run, "node")
	c.goesOn(10, time.Minute)
	v, sent := c.versions(key), 0
	for _, n := range c.sends {
		sent += n
	}
	if v[0].hold == "" || v[0].hold != v[1].hold || c.searches != 1 || sent != 2 {
		t.Errorf("they have %.8s and %.8s, after %d searches and %d adds\n%s", v[0].hold, v[1].hold, c.searches, sent, strings.Join(c.trace, "\n"))
	}
}

// A version that still has an add of its own under way when the other one gets its copy has that
// copy too once its own add has come to nothing, at the hourly look, though it has no try left.
func TestCopyOfAnotherVersionAfterItsOwnAdd(t *testing.T) {
	c, key := oneTitle(t, 7, 0, func(source, release string) bool {
		return source != "c" && strings.Contains(release, "-1080-0")
	})
	c.loads = func(r core.Release) time.Duration {
		if r.IndexerID == "a" { // for the second version alone
			return 50 * time.Minute
		}
		return 10 * time.Minute
	}
	c.st.SetTries(func() int { return 1 }, nil)
	_, err := c.service.Keep(t.Context(), crowdOwner, key)
	check(t, err)
	c.goesOn(20, time.Minute)
	its := crowdRelease(key, "a", 1080, 0).InfoHash
	for _, a := range c.accounts {
		if item := a.items[its]; item != nil {
			item.fails = true
		}
	}
	if v := c.versions(key); v[0].hold == "" || v[1].hold != "" || v[1].job.Adds != 1 {
		t.Fatalf("before its own add is over: %+v\n%s", v, strings.Join(c.trace, "\n"))
	}
	searches := c.searches
	c.goesOn(100, time.Minute)
	if v := c.versions(key); v[0].hold != v[1].hold || v[1].job.ID != 0 || c.searches != searches || c.claims != 2 {
		t.Errorf("they have %.8s and %.8s, after %d more searches and %d adds\n%s", v[0].hold, v[1].hold, c.searches-searches, c.claims, strings.Join(c.trace, "\n"))
	}
}

// withCopies has a copy in both versions, of which the first asks a and c and the other one a and
// b. A copy can be played, and be replaced by one that better says is better by its name.
func withCopies(t *testing.T, better func(name string) bool) (c *crowd, key core.RatingKey) {
	t.Helper()
	c, key = oneTitle(t, 5, 1, func(string, string) bool { return true })
	c.loads = func(core.Release) time.Duration { return time.Minute }
	_, err := c.service.Keep(t.Context(), crowdOwner, key)
	check(t, err)
	c.goesOn(100, time.Minute)
	for _, v := range c.versions(key) {
		if v.hold == "" {
			t.Fatalf("version %d has no copy\n%s", v.n, strings.Join(c.trace, "\n"))
		}
	}
	c.exec(`INSERT INTO keep_identities(provider_id,credential_fp,account_fp) VALUES('one','one cred','one user'),('two','two cred','two user')`)
	c.exec(`UPDATE keep_holds SET vault_key='bt:'||content_key`)
	c.exec(`UPDATE vault_releases SET crc=1,dead=0`)
	c.exec(`UPDATE keep_bindings SET payload_crc=1 WHERE hold_id IS NOT NULL`)
	c.exec(`UPDATE keep_routes SET selection='{"all":true}'`)
	c.service.StoredTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) { return crowdTitle(key), nil }
	c.service.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
		return core.KeepTarget{State: core.KeepTargetBelow}, nil
	}
	c.matches.Better = func(_ *core.Title, _ string, _, candidate core.KeepCopy) (core.KeepComparison, error) {
		return core.KeepComparison{Better: better(candidate.Name), Why: core.KeepWhyQuality}, nil
	}
	c.turn = runner.LedTerm(c.run, "node")
	c.now, c.searches = c.now.Add(2*time.Hour), 0
	return c, key
}

// Who is searched for in a round is one question for the step that searches and for the others. A
// person has a better copy looked for in all versions of a film that is in cinemas still: one
// round asks for both.
func TestBetterCopiesOfAFilmInCinemas(t *testing.T) {
	c, key := withCopies(t, func(string) bool { return false })
	c.matches.Title = func(_ context.Context, k core.RatingKey) (*core.Title, error) {
		of := crowdTitle(k)
		of.Released, of.HomeReleaseChecked = c.now.AddDate(0, 0, -20), true
		of.Year = of.Released.Year()
		return of, nil
	}
	_, err := c.service.Act(t.Context(), crowdOwner, key, keep.ActionSearch)
	check(t, err)
	from := len(c.trace)
	if c.goesOn(1, time.Minute); c.searches != 1 {
		t.Errorf("%d searches\n%s", c.searches, strings.Join(c.trace[from:], "\n"))
	}
}

// A list has a better copy looked for in a title whose versions ask different sources. The turn is
// over for a version once one of its own has answered. One that heard nothing asks again by itself,
// and nobody whom the other one had an answer of: when its sources said, or as often as a list
// tries it. If nobody was heard the title comes again in both.
func TestListAndTheSourcesOfEachVersion(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name   string
		silent string        // the sources that do not answer
		until  time.Duration // and say until when; zero: they do not
		asked  []string      // the sources of each search
		better int           // versions that get another copy
	}{
		{"the sources of one say when", "ab", 30 * time.Minute, []string{"abc", "ab"}, 1},
		{"all say when", "abc", 30 * time.Minute, []string{"abc", "abc"}, 2},
		{"the sources of one never answer", "ab", 0, []string{"abc", "ab", "ab"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, key := withCopies(t, func(name string) bool { return strings.Contains(name, "-B") || tc.better == 2 })
			had := c.versions(key)
			for _, s := range c.sources {
				if strings.Contains(tc.silent, s.ID) {
					if s.fails = tc.until == 0; !s.fails {
						s.all = c.now.Add(tc.until)
					}
				}
			}
			_, _, err := c.service.SearchTitles(t.Context(), crowdOwner, keep.SearchMany, []keep.WalkTitle{{Key: key}})
			check(t, err)
			from := len(c.trace)
			var asked []string
			for began := c.now; c.now.Before(began.Add(day)); {
				was := c.searches
				if c.now.Sub(began) == 5*time.Minute { // another server leads
					c.turn = runner.LedTerm(c.run, "node")
				}
				if c.goesOn(1, 5*time.Minute); c.searches != was {
					of := ""
					for _, to := range c.last[key].to {
						of += to.source
					}
					asked = append(asked, of)
				}
			}
			better := 0
			for i, v := range c.versions(key) {
				if v.hold != had[i].hold {
					better++
				}
				if v.job.ID != 0 {
					t.Errorf("version %d has a job still: %s", v.n, crowdJob(v.job))
				}
			}
			if !slices.Equal(asked, tc.asked) || better != tc.better {
				t.Errorf("asked %q, want %q; %d better copies, want %d\n%s", asked, tc.asked, better, tc.better, strings.Join(c.trace[from:], "\n"))
			}
		})
	}
}

// The pause of a source can end just before the day of a search for a better copy does. The title is
// asked for then, whoever was silent: what is spread a little does not go past the end of the day.
func TestSourcesThatAreBackAtTheEndOfTheDay(t *testing.T) {
	runner.Jitters(t, func() float64 { return 0.9 })
	for _, silent := range []string{"ab", "abc"} {
		c, key := withCopies(t, func(name string) bool { return strings.Contains(name, "-B") })
		back := c.now.Add(23*time.Hour + 59*time.Minute)
		for _, s := range c.sources {
			if strings.Contains(silent, s.ID) {
				s.all = back
			}
		}
		_, _, err := c.service.SearchTitles(t.Context(), crowdOwner, keep.SearchMany, []keep.WalkTitle{{Key: key}})
		check(t, err)
		from := len(c.trace)
		c.goesOn(2, time.Minute)
		c.now = back
		if c.goesOn(6, time.Minute); c.searches != 2 {
			t.Errorf("%s were silent: %d searches\n%s", silent, c.searches, strings.Join(c.trace[from:], "\n"))
		}
	}
}

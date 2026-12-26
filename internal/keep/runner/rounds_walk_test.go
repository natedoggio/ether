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

// A list has a title searched for in the version that misses its copy, and meanwhile a person has
// it searched for in all. So that version has another turn, beside the one that has a copy, and
// asks nobody in it: the round of the title still answers. That answers for the other one too, if
// all that it may ask was asked, and else it asks once more.
func TestPressWhileAListIsAtATitle(t *testing.T) {
	for _, same := range []bool{true, false} { // whether both versions ask the same sources
		c := newCrowd(t, 1)
		for seed := uint64(2); c.usenet; seed++ {
			c = newCrowd(t, seed)
		}
		key := c.titles[0]
		for _, title := range c.titles {
			c.forget(title)
		}
		c.titles, c.many[key], c.calm = []core.RatingKey{key}, 1, true
		if same {
			for i := range c.cfg.Quality.Profiles {
				c.cfg.Quality.Profiles[i].Sources = nil
			}
			c.rules.UpdateConfig(c.cfg)
		}
		for _, s := range c.sources {
			for id := range s.rows {
				s.rows[id] = strings.Contains(id, "-1080-") // for the first version only
			}
		}
		works := func(minutes int) {
			for range minutes {
				check(t, c.turn(t.Context()))
				c.now = c.now.Add(time.Minute)
			}
		}
		_, err := c.service.Keep(t.Context(), crowdOwner, key)
		check(t, err)
		works(20)
		// The copy that it has now can be played, and be replaced by a better one.
		c.exec(`INSERT INTO keep_identities(provider_id,credential_fp,account_fp) VALUES('one','one cred','one user'),('two','two cred','two user')`)
		c.exec(`UPDATE keep_holds SET vault_key='bt:'||content_key`)
		c.exec(`UPDATE vault_releases SET crc=1,dead=0`)
		c.exec(`UPDATE keep_bindings SET payload_crc=1 WHERE hold_id IS NOT NULL`)
		c.exec(`UPDATE keep_routes SET selection='{"all":true}'`)
		c.service.StoredTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) { return crowdTitle(key), nil }
		c.service.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: core.KeepTargetBelow}, nil
		}
		c.matches.Better = func(*core.Title, string, core.KeepCopy, core.KeepCopy) (core.KeepComparison, error) {
			return core.KeepComparison{}, nil
		}
		c.turn = runner.LedTerm(c.run, "node")
		c.now, c.searches = c.now.Add(2*time.Hour), 0
		_, err = c.service.GiveVersion(t.Context(), crowdOwner, c.household()[1], func(core.RatingKey) bool { return true })
		check(t, err)
		c.then = func() {
			_, _, err := c.service.SearchTitles(t.Context(), crowdOwner, keep.SearchMany, []keep.WalkTitle{{Key: key}})
			check(t, err)
		}
		from := len(c.trace)
		works(1)
		first := c.searches
		works(10)
		var steps []string
		for _, line := range c.trace[from:] {
			if _, of, ok := strings.Cut(line, "step of job "); ok {
				_, of, _ = strings.Cut(of, ", ")
				of, _, _ = strings.Cut(of, " of ")
				steps = append(steps, of)
			}
		}
		more := 0
		if !same {
			more = 1
		}
		if want := []string{"version 1", "version 1", "version 0"}; !slices.Equal(steps, want) || first != 1 || c.searches-first != more {
			t.Errorf("the same sources %t: steps %q, %d searches and then %d, want %q, 1 and then %d\n%s", same, steps, first, c.searches-first, want, more, strings.Join(c.trace[from:], "\n"))
		}
	}
}

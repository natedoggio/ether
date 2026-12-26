package keep

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a person is told of the seasons.
func TestSeasonProgress(t *testing.T) {
	h := newHousehold(t)
	told := func(show int64) string {
		var out []string
		of := must(h.s.seasonProgress(t.Context(), core.ShowKey(show), h.inUse()))
		for n := range 4 {
			if p, ok := of[n]; ok {
				line := fmt.Sprintf("%d: %d of %d %s", n, p.Held, p.Wanted, p.State)
				if !p.Until.IsZero() {
					line += " " + p.Until.Sub(h.clock.db).String()
				}
				out = append(out, strings.TrimSpace(line))
			}
		}
		return strings.Join(out, ", ")
	}
	if got := told(1); got != "" {
		t.Errorf("not kept: %s", got)
	}
	h.offers = func(e core.ListedEpisode) string {
		if e.Season == 2 {
			return ""
		}
		return "p:1*"
	}
	h.files = func(_ string, e core.ListedEpisode) bool { return e.Episode < 3 }
	k := h.keep(1, 3, 2)
	if got := told(1); got != "1: 0 of 3 queued, 2: 0 of 2 queued" {
		t.Errorf("kept: %s", got)
	}
	for len(must(h.s.DueJobs(t.Context(), 1))) == 0 {
		if did, _, err := h.seasons.Next(t.Context()); err != nil || !did {
			h.clock.db = h.clock.db.Add(time.Minute)
		}
	}
	if got := told(1); !strings.HasPrefix(got, "1: 0 of 3 adding, 2: 0 of 2") {
		t.Errorf("with a lead: %s", got)
	}
	must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled'`))
	if got := told(1); !strings.HasPrefix(got, "1: 0 of 3 queued") {
		t.Errorf("with a lead that is over: %s", got)
	}
	must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='queued'`))
	h.work()
	h.clock.db = h.clock.db.Add(time.Minute)
	h.work()
	if got := told(1); !strings.HasPrefix(got, "1: 2 of 3 due 7") || !strings.Contains(got, "2: 0 of 2 due 7") {
		t.Errorf("done: %s", got)
	}
	must(wishes(h.s).Keep(t.Context(), owner2, core.EpisodeKey(1, 1, 3)))
	if got := told(1); !strings.HasPrefix(got, "1: 2 of 3 elsewhere, ") {
		t.Errorf("a person's job: %s", got)
	}
	off := false
	must(wishes(h.s).EditShow(t.Context(), keeper, k.ID, must(h.s.Get(t.Context(), k.ID)).Revision, ShowEdit{Auto: &off}))
	if got := told(1); got != "1: 2 of 3 off, 2: 0 of 2 off" {
		t.Errorf("nothing by itself: %s", got)
	}
}

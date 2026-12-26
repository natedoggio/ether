package match

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A title of a list waits only for a source whose turn is near: any other that is missing
// is lost for its search, and what the others have is used. Where no source answered the
// step says so, and until when, for the list. TestAMissingSource has the same for a title
// that somebody pressed for.
func TestTitleOfAListAndAMissingSource(t *testing.T) {
	for _, kind := range gapJobs() {
		if strings.HasPrefix(kind.name, "pick") {
			continue // a list passes over those
		}
		for _, g := range gapKinds {
			for _, found := range []string{"usable", "nothing"} {
				t.Run(kind.name+"/"+g.name+"/"+found, func(t *testing.T) {
					w := newGapWorld(t, kind, found, g.err)
					search := w.Search
					w.Search = func(ctx context.Context, title *core.Title, as core.KeepAsker) ([]core.Release, error) {
						core.NoteSourceAnswer(ctx, core.SourceHeld, w.now.Add(g.until), core.KeepCoverageIndexerShare)
						return search(ctx, title, as)
					}
					must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET batch='list-b' WHERE id=?`, w.j.ID))
					w.j.Batch = "list-b"
					ctx, heard := core.WithSourceAnswers(t.Context())
					r := w.NewPass().Run(ctx, leaseJob(t, w.Sources, w.j))
					if r.Release != nil {
						r.Release()
					}
					if at := heard.Waits(); !at.Equal(w.now.Add(g.until)) {
						t.Errorf("the list hears of a share again at %v", at)
					}
					uses := r.Settle != nil || r.Verdict == runner.Matched
					source := time.Time{}
					if g.spaced || g.nobody {
						source = w.now.Add(g.until)
					}
					if uses != (found == "usable" && !g.spaced) || !r.Source.Equal(source) || r.Nobody != g.nobody {
						t.Errorf("uses it %v, waits until %v, nobody %v", uses, r.Source, r.Nobody)
					}
				})
			}
		}
	}
}

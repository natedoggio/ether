package match

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// The binding of an NZB says which episode its file was chosen for. When the
// title is marked, because its number is another episode's now, that file is
// not taken for it again, though its name would fit any episode; the next NZB
// is.
func TestNZBOfARenumberedShow(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	n := usenet(t, &s, map[string]upload{"a": {files: "a8f3.mkv"}, "b": {files: "b7e2.mkv"}})
	title := episode
	title.IDs.TMDB = 5
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := title; return &t, nil }
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, nil
	}
	bound := func(j keep.Job, file string) keep.Job {
		t.Helper()
		done := follow(t, s, j)
		b := must(s.Store.Bindings(ctx, j.KeepID))[0]
		about, marked := must2(s.Store.About(ctx, j.KeepID, j.TitleKey))
		if done.Status != keep.JobDone || b.FilePath != file || marked || about.ID != title.IDs.TMDB {
			t.Fatalf("%+v, bound %+v for %+v", done, b, about)
		}
		return done
	}
	bound(j, "a8f3.mkv")

	title.IDs.TMDB = 77
	db, _ := testDBs.Load(s.Store)
	must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=1`))
	service, owner := keep.Service{Store: s.Store, StoredTitle: s.Title}, keep.Principal{ID: 1, Owner: true}
	must(service.Act(ctx, owner, j.TitleKey, keep.ActionSearch))
	jobs := must(s.Store.Jobs(ctx, j.KeepID))
	i := slices.IndexFunc(jobs, func(j keep.Job) bool { return j.Status == keep.JobQueued })
	if i < 0 {
		t.Fatalf("no job waits: %+v", jobs)
	}
	if got := tried(bound(jobs[i], "b7e2.mkv")); got != "a wrong-file, b matched" {
		t.Error(got)
	}
	if !slices.Equal(n.fetched, []string{"a", "b"}) {
		t.Error("downloaded", n.fetched)
	}
}

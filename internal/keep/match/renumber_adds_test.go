package match

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// addedFor gives the job an open add of the pack, sent for the episode as it is
// in the fixture, whose item has finished.
func addedFor(t *testing.T, pick bool) (Sources, keep.Job, *sql.DB) {
	t.Helper()
	ctx := t.Context()
	s, j := execution(t)
	v, _ := testDBs.Load(s.Store)
	db := v.(*sql.DB)
	must(db.ExecContext(ctx, `UPDATE keep_bindings SET story='tmdb:50'`))
	rows, picked := pickRows()
	if pick {
		p := pickOf(picked)
		p.Episode = "tmdb:50"
		j.Reason, j.ResumeRelease = keep.ReasonPicked, p.encode()
		j = must(s.Store.UpdateJob(ctx, j))
	}
	now := episode
	now.IDs.TMDB = 50
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { t := now; return &t, nil }
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows[4:5], nil }
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
	}
	j = finish(t, s, j, s.NewPass().Run(ctx, j))
	if j.Outcome != keep.JobDownloading || len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) != 1 {
		t.Fatalf("%+v", j)
	}
	heldItems(&s, picked.TorrentInfoHash())
	return s, j, db
}

// An add that was sent for an episode is bound under the number its file was
// chosen by, also when the episode has another one by the time it has finished.
// The job reads its title once for all it does with the add.
func TestOwnAddOfARenumberedEpisode(t *testing.T) {
	for _, pick := range []bool{false, true} {
		t.Run(fmt.Sprint("picked ", pick), func(t *testing.T) {
			ctx := t.Context()
			s, j, db := addedFor(t, pick)
			reads := 0
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) {
				t := episode
				t.Episode, t.IDs.TMDB = 7, 50
				if reads++; reads > 1 {
					t.IDs.TMDB = 99
				}
				return &t, nil
			}
			j = leaseJob(t, s, j)
			r := s.NewPass().Run(ctx, j)
			if j = finish(t, s, j, r); j.Status != keep.JobDone || reads != 1 {
				t.Fatalf("%+v after %d reads", j, reads)
			}
			var story, number, path string
			check(t, db.QueryRowContext(ctx, `SELECT story,story_number,file_path FROM keep_bindings`).Scan(&story, &number, &path))
			if story != "tmdb:50" || number != "s1e2" || path != member {
				t.Errorf("bound %s to %s as %s", path, story, number)
			}
		})
	}
}

// The key is another episode's, or nobody's, while the title's own add goes on:
// nothing is bound. An add whose item has finished ends a day after its send,
// or it would keep the owner's Search away for as long.
func TestOwnAddOfATitleElsewhere(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
		moving  bool // its item still downloads
		after   time.Duration
		ends    bool
	}{
		{"soon after the send", false, false, time.Hour, false},
		{"a day after it", false, false, keep.StopLimit, true},
		{"a day after it, no episode there", true, false, keep.StopLimit, true},
		{"a day after it, still downloading", false, true, keep.StopLimit, false},
	} {
		for _, pick := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, ", picked ", pick), func(t *testing.T) {
				ctx := t.Context()
				s, j, _ := addedFor(t, pick)
				if tc.moving {
					a := s.Inventories(ctx)[0]
					for _, items := range a.Items {
						items[0].State = debrid.ObservedTransfer
					}
				}
				s.Title = func(context.Context, core.RatingKey) (*core.Title, error) {
					t := episode
					t.IDs.TMDB = 99
					if tc.missing {
						return nil, core.ErrNotFound
					}
					return &t, nil
				}
				s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(tc.after), nil })
				j = leaseJob(t, s, j)
				r := s.NewPass().Run(ctx, j)
				if !tc.ends {
					if r.Verdict != runner.Renumbered || r.Settle != nil || r.Publish != nil || r.Err != nil {
						t.Fatalf("%+v", r)
					}
					return
				}
				service, owner := keep.Service{Store: s.Store}, keep.Principal{ID: 1, Owner: true}
				if j = settle(t, s, j, r); len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) != 0 || must(s.Store.Bindings(ctx, j.KeepID))[0].HoldID != 0 {
					t.Fatalf("%+v", j)
				}
				if pick {
					if j.Status != keep.JobFailed {
						t.Errorf("the pick goes on: %+v", j)
					}
					return
				}
				if _, err := service.Act(ctx, owner, j.TitleKey, keep.ActionSearch); err != nil {
					t.Errorf("search: %v", err)
				}
			})
		}
	}
}

// A pack of which a kept episode has its file under another number than it has
// now is numbered otherwise than the show: its S01E03 is not the show's third
// episode, and a job does not take it from there unseen. The search decides.
func TestHeldPackOfARenumberedShow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lead  keep.Story // the lead episode, which has the pack, as it is now
		found bool
	}{
		{"as it was", keep.Story{By: core.MetadataTMDB, ID: 50, Season: 1, Episode: 2}, true},
		{"it has another number", keep.Story{By: core.MetadataTMDB, ID: 50, Season: 1, Episode: 3}, false},
		{"another episode is there", keep.Story{By: core.MetadataTMDB, ID: 99, Season: 1, Episode: 2}, false},
		{"none is there", keep.Story{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPackShow(t, 6, 6)
			title := w.Title
			w.Title = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
				t, err := title(ctx, key)
				t.IDs.TMDB = int64(48 + t.Episode)
				return t, err
			}
			lead := w.held()
			w.Stories = func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]keep.CatalogueStory, error) {
				if !slices.Equal(keys, []core.RatingKey{lead.TitleKey}) {
					t.Errorf("asks for %v", keys)
				}
				if !tc.lead.Known() {
					return nil, nil
				}
				return map[core.RatingKey]keep.CatalogueStory{lead.TitleKey: {Show: core.ShowKey(2), Story: tc.lead}}, nil
			}
			j := w.run(w.NewPass(), w.job(4))
			if found := j.Status == keep.JobDone; found != tc.found || (len(w.searched) == 0) != tc.found {
				t.Errorf("%+v, searched %v", j, w.searched)
			}
		})
	}
	// What cannot be read leaves it to the search too.
	w := newPackShow(t, 6, 6)
	w.held()
	w.Stories = func(context.Context, []core.RatingKey) (map[core.RatingKey]keep.CatalogueStory, error) {
		return nil, errors.New("no answer")
	}
	if j := w.run(w.NewPass(), w.job(4)); j.Status == keep.JobDone || len(w.searched) != 1 {
		t.Errorf("%+v, searched %v", j, w.searched)
	}
}

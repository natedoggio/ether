package match

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

const oldName = "Old.Name"

// blockKinds are what a block can know of the torrent content that is offered as the
// release id: that ID, the torrent, or nothing but the name the title's copy of it had.
var blockKinds = []struct {
	name string
	had  bool // the title had a copy of it
	of   func(id, content string, r core.Release) bool
}{
	{"by its ID", false, func(id, _ string, r core.Release) bool { return r.ID == id }},
	{"by its torrent", false, func(_, content string, r core.Release) bool { return r.TorrentInfoHash() == content }},
	{"by the name that it had", true, func(_, _ string, r core.Release) bool { return r.Name == oldName }},
}

// had binds a title to a torrent that was called by its old name.
func had(t *testing.T, s Sources, id int64, content string) {
	t.Helper()
	ctx := t.Context()
	h := must(s.Store.PutHold(ctx, keep.Hold{ReleaseID: "was", Protocol: core.ProtocolTorrent, ContentKey: content, Name: "Now.Name"}))
	must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_bindings SET hold_id=?,release_id='was',release_name=?,named_hold=? WHERE keep_id=?`, h.ID, oldName, h.ID, id))
}

// No job takes a refused release, whatever its block knows of it, and the next one is
// tried. Without the block it takes that.
func TestRefusedInASearch(t *testing.T) {
	rows := rankedRows(2)
	for _, m := range blockKinds {
		for _, blocked := range []bool{true, false} {
			s, j := execution(t)
			if m.had {
				had(t, s, j.KeepID, rows[0].InfoHash)
			}
			s.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
				return blocked && m.of(rows[0].ID, rows[0].InfoHash, r)
			}})
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
			inventories := s.Inventories
			s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				out := inventories(ctx)
				for i := range out {
					out[i].Items = map[string][]debrid.KeepItem{}
					for _, r := range rows {
						out[i].Items[r.InfoHash] = []debrid.KeepItem{{ID: "item", State: debrid.ObservedFinished}}
					}
				}
				return out
			}
			want := rows[0].ID
			if blocked {
				want = rows[1].ID
			}
			if j, _ = turn(t, s, j); bound(t, s, j) != want || strings.Contains(tried(j), rows[0].ID) == blocked {
				t.Errorf("%s, blocked %v: bound to %q after %s", m.name, blocked, bound(t, s, j), tried(j))
			}
		}
	}
}

// Of a pack that the show has already an episode takes no file that is refused, neither
// with the others nor by its own job; the others do.
func TestRefusedInAHeldPack(t *testing.T) {
	id := core.TargetReleaseID("parent", core.ReleaseTarget{Season: 1, Episode: 3})
	for _, m := range blockKinds {
		t.Run(m.name, func(t *testing.T) {
			w := newSeasonShow(t, 4, 4)
			w.holds()
			three := w.of(3)
			if m.had {
				had(t, w.Sources, three.ID, fixtureHash)
				must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,found_at,due,why) VALUES(?,(SELECT hold_id FROM keep_bindings WHERE keep_id=?),'refused','refused',1,0,1,0,'another')`, three.ID, three.ID))
			}
			w.Store.SetRepairs(keep.RepairEnv{Refused: func(key core.RatingKey, r core.Release, _ time.Time) bool {
				return key == three.TitleKey && m.of(id, fixtureHash, r)
			}})
			got, err := w.bindAll(4)
			if err != nil || got[3] != keep.FilledSkipped || got[1] != keep.FilledBound || got[4] != keep.FilledBound {
				t.Errorf("together: %v, %v", got, err)
			}
			var searched []int
			w.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
				searched = append(searched, title.Episode)
				return nil, nil
			}
			j := w.run(w.NewPass(), must(w.Store.AddJob(t.Context(), keep.Job{KeepID: three.ID, Kind: keep.JobAdd})))
			if j.Status == keep.JobDone || fmt.Sprint(searched) != "[3]" {
				t.Errorf("by its own job: %s %s, searched for %v", j.Status, j.Outcome, searched)
			}
		})
	}
}

// Episodes get a better copy together. One that is blocked in the last moment keeps what it
// has, and holds up none of the others.
func TestRefusedAmongBetterEpisodes(t *testing.T) {
	w := betterShow(t, 6)
	four := core.EpisodeKey(2, 1, 4)
	blocked := false
	w.Bars = func(key core.RatingKey, _ core.Release) bool { // what is asked last before the binding
		blocked = blocked || key == four
		return false
	}
	w.Store.SetRepairs(keep.RepairEnv{Refused: func(key core.RatingKey, r core.Release, _ time.Time) bool {
		return blocked && key == four && r.TorrentInfoHash() == fixtureHash
	}})
	if got, err := w.improve(6); err != nil || count(got, keep.FilledBound) != 4 || got[4] != keep.FilledSkipped {
		t.Errorf("%v, %v", got, err)
	}
}

// The block of an episode's copy is gone, and that is not written yet: it takes no file of a
// pack that the others get theirs from.
func TestTakenBackWhileAPackIsBound(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		w := newSeasonShow(t, 4, 4)
		w.holds()
		three, was := w.of(3), hashOf("was")
		had(t, w.Sources, three.ID, was)
		must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,found_at,due,why) VALUES(?,(SELECT hold_id FROM keep_bindings WHERE keep_id=?),'refused','refused',1,0,1,0,'another')`, three.ID, three.ID))
		w.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
			return blocked && r.TorrentInfoHash() == was
		}})
		want := keep.FilledSkipped
		if blocked {
			want = keep.FilledBound
		}
		if got, err := w.bindAll(4); err != nil || got[3] != want || got[4] != keep.FilledBound {
			t.Errorf("blocked %v: %v, %v", blocked, got, err)
		}
	}
}

// A block that comes while a release is sent, while its files are selected, or while it
// waits for that, stops it there. So does a strict pin of another one.
func TestRefusedOnItsWay(t *testing.T) {
	rows := rankedRows(1)
	for n, when := range slices.Repeat([]string{"before it is sent", "before its files are selected", "while it waits for that", "never"}, 2) {
		pinned, ends := n >= 4, "refused"
		if pinned {
			ends = keep.AttemptUnfit // it says nothing of the release
		}
		t.Run(fmt.Sprintf("%s, pinned %t", when, pinned), func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			blocked := false
			s.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
				return !pinned && blocked && r.TorrentInfoHash() == rows[0].InfoHash
			}})
			s.Bars = func(_ core.RatingKey, r core.Release) bool {
				return pinned && blocked && r.TorrentInfoHash() == rows[0].InfoHash
			}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
			var said, selected error
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				blocked = when == "before it is sent"
				if said = authorize(ctx, id, q); said != nil {
					return debrid.KeepReceipt{}, said
				}
				blocked = when == "before its files are selected"
				selected = q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "item", FileIDs: []string{"old"}})
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepInterrupted, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			r := s.NewPass().Run(ctx, j)
			if (said != nil) != (when == "before it is sent") || (selected != nil) != (when == "before its files are selected") {
				t.Fatalf("sent %v, selected %v", said, selected)
			}
			if said != nil || selected != nil {
				return
			}
			j = proveSelectionNeeded(t, s, settle(t, s, j, r))
			blocked = when == "while it waits for that"
			asked := 0
			s.ResumeSelection = func(context.Context, string, debrid.KeepResume) error { asked++; return nil }
			if r = s.NewPass().Run(ctx, j); (asked == 0) != blocked || blocked && (r.Settle == nil || r.Settle.Unusable != ends) {
				t.Errorf("asked %d times, %+v", asked, r)
			}
		})
	}
}

// A pack that nobody may have a file of is not even read.
func TestRefusedPackIsNotRead(t *testing.T) {
	w := newSeasonShow(t, 4, 4)
	w.holds()
	w.Store.SetRepairs(keep.RepairEnv{Refused: func(core.RatingKey, core.Release, time.Time) bool { return true }})
	if got, err := w.bindAll(4); err != nil || count(got, keep.FilledSkipped) != 4 || w.asked["one"] != 0 {
		t.Errorf("%v, %v, %d requests", got, err, w.asked["one"])
	}
}

// What was lost is not put back once it is refused.
func TestRefusedInARepair(t *testing.T) {
	for _, m := range blockKinds {
		w, two, _ := lost(t, func(w *seasonShow, two keep.Binding) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_bindings SET release_name=?,named_hold=hold_id WHERE hold_id IS NOT NULL`, oldName))
		})
		start, ok := w.repair()
		if !ok {
			t.Fatal("no repair")
		}
		w.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
			return m.of(two.ReleaseID, fixtureHash, r)
		}})
		sent := w.answers(debrid.KeepReady, nil)
		j := w.run(w.NewPass(), start)
		if last, _ := j.LastAttempt(); j.Status != keep.JobFailed || last.Outcome != keep.AttemptUnfit || len(*sent) != 0 {
			t.Errorf("%s: %s, sent %v, %+v", m.name, j.Status, *sent, j.Attempts)
		}
	}
}

// A search puts what its title has lost before what it found, but not once that is refused.
func TestRefusedWhereItWasLost(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		w, two, _ := lost(t, func(w *seasonShow, two keep.Binding) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE keep_bindings SET release_name=?,named_hold=hold_id WHERE hold_id IS NOT NULL`, oldName))
		})
		w.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool { return blocked && r.Name == oldName }})
		w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return nil, nil }
		sent := w.answers(debrid.KeepReady, nil)
		w.run(w.NewPass(), must(w.Store.AddJob(t.Context(), keep.Job{KeepID: two.KeepID, Kind: keep.JobAdd})))
		if (len(*sent) == 0) != blocked {
			t.Errorf("blocked %v: sent %v", blocked, *sent)
		}
	}
}

// An import takes over no copy that is refused, and lifts no block: the title is looked for.
func TestRefusedInAnImport(t *testing.T) {
	a := hashOf("a")
	const name = "A.Film.2020.1080p.WEB-DL.H264-GRP"
	for _, m := range []struct {
		name string
		of   func(core.Release) bool
	}{
		{"by its torrent", func(r core.Release) bool { return r.InfoHash == a }},
		{"by its name", func(r core.Release) bool { return r.Name == name }},
	} {
		for _, blocked := range []bool{true, false} {
			w := newArrWorld(t)
			w.has(a, name, sized("a.film.mkv", 11))
			w.came[3] = keep.ImportCopy{Hash: a, Name: name}
			at := executionTime.Add(-time.Hour)
			w.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, chosen time.Time) bool {
				return blocked && m.of(r) && (chosen.IsZero() || at.After(chosen))
			}})
			w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 11}))
			w.confirm("radarr", keep.ImportConfirm{})
			want := a
			if blocked {
				want = "missing"
			}
			if got := w.of(film); got != want || w.left("radarr") != 0 {
				t.Errorf("%s, blocked %v: %s", m.name, blocked, got)
			}
		}
	}
}

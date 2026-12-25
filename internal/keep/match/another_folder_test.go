package match

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Of a torrent with two shows that only their folders tell apart, no way to a copy
// takes the other show's file for the episode. A release that a person picked for the
// title is theirs to judge, and gives what it has.
func TestAnotherShowsFolder(t *testing.T) {
	const own = "Signal/S01E02.mkv"
	files := func(folder string) []debrid.KeepFile {
		return []debrid.KeepFile{file(own), file(folder + "/S01E04.mkv")}
	}
	hash := rankedHash(3)
	finds := func(w *seasonShow, hash string) {
		w.Search = func(_ context.Context, title *core.Title, _ string) ([]core.Release, error) {
			w.searched = append(w.searched, title.Episode)
			return []core.Release{packFor(title.Episode, hash)}, nil
		}
	}
	none := func(w *seasonShow) {
		w.Search = func(_ context.Context, title *core.Title, _ string) ([]core.Release, error) {
			w.searched = append(w.searched, title.Episode)
			return nil, nil
		}
	}
	pick := func(w *seasonShow, hash string) keep.Job {
		j := w.job(4)
		j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(packFor(4, hash)).encode()
		return must(w.Store.UpdateJob(w.Context(), j))
	}
	for _, way := range []struct {
		name string
		run  func(w *seasonShow) keep.Job
		pick bool
	}{
		{name: "a pack that another episode has", run: func(w *seasonShow) keep.Job {
			w.holds()
			none(w)
			j := w.run(w.NewPass(), w.job(4))
			if !slices.Equal(w.searched, []int{4}) {
				t.Errorf("searched for %v", w.searched)
			}
			return j
		}},
		{name: "a single episode, there already", run: func(w *seasonShow) keep.Job {
			finds(w, fixtureHash)
			w.answers("", core.ErrSourceUnavailable)
			return w.run(w.NewPass(), w.job(4))
		}},
		{name: "a single episode, downloaded", run: func(w *seasonShow) keep.Job {
			finds(w, hash)
			w.account.Items = nil
			w.answers(debrid.KeepPending, nil)
			return w.run(w.NewPass(), w.arrives(w.run(w.NewPass(), w.job(4)), hash))
		}},
		{name: "a single episode, there at once", run: func(w *seasonShow) keep.Job {
			finds(w, hash)
			w.account.Items = nil
			w.answers(debrid.KeepReady, nil)
			return w.run(w.NewPass(), w.job(4))
		}},
		{name: "a season's job", run: func(w *seasonShow) keep.Job { return w.run(w.NewPass(), w.give(4, fixtureHash)) }},
		{name: "the rest of a season", run: func(w *seasonShow) keep.Job {
			w.holds()
			if got := must(w.bindAll(6)); got[4] != keep.FilledAbsent {
				t.Errorf("said %q", got[4])
			}
			return keep.Job{KeepID: w.of(4).ID}
		}},
		{name: "a pick, there already", pick: true, run: func(w *seasonShow) keep.Job {
			finds(w, fixtureHash)
			return w.run(w.NewPass(), pick(w, fixtureHash))
		}},
		{name: "a pick, downloaded", pick: true, run: func(w *seasonShow) keep.Job {
			finds(w, hash)
			w.account.Items = nil
			w.answers(debrid.KeepPending, nil)
			return w.run(w.NewPass(), w.arrives(w.run(w.NewPass(), pick(w, hash)), hash))
		}},
	} {
		for _, folder := range []string{"Harbour Lights"} {
			t.Run(way.name+"/"+folder, func(t *testing.T) {
				w := newSeasonShow(t, 6, 6)
				w.files = files(folder)
				j := way.run(w)
				if b := w.binding(j); (b.HoldID != 0) != way.pick || way.pick && b.FilePath != folder+"/S01E04.mkv" {
					t.Fatalf("binding %+v, job %+v", b, j)
				}
			})
		}
	}
	for _, folder := range []string{"Harbour Lights", "Signal"} {
		mine, title := folder == "Signal", epTitle(core.EpisodeKey(2, 1, 4))
		s, _ := fixture(t)
		var list []vault.TorrentFile
		var l vault.Layout
		for _, f := range files(folder) {
			list, l.Members = append(list, vault.TorrentFile{Path: f.Path, Size: f.Size}), append(l.Members, vault.Member{Name: f.Path, Size: f.Size})
		}
		must(s.Vault.Put(t.Context(), vault.PutRequest{Release: packFor(4, hash), Torrent: &vault.Torrent{InfoHash: hash, Files: list}}))
		has, known, err := PackEpisodes(s.Vault)(t.Context(), []core.Release{packFor(4, hash)}, []*core.Title{title})
		if err != nil || !known || !slices.Equal(has, []bool{mine}) {
			t.Errorf("a stored list with %s: %v %v %v", folder, has, known, err)
		}
		if m, ok := chooseNZB(title, packFor(4, hash), &l, false); ok != mine {
			t.Errorf("a posting with %s: %q", folder, m.Name)
		}
	}
}

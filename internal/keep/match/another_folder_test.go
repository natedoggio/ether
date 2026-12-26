package match

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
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
	// Folders with one for the season in them have it in both shows, and the catalogue
	// calls the season so too.
	files := func(folder string) []debrid.KeepFile {
		return []debrid.KeepFile{file(path.Join("Signal", seasonIn(folder), "S01E02.mkv")), file(folder + "/S01E04.mkv")}
	}
	hash := rankedHash(3)
	finds := func(w *seasonShow, hash string) {
		w.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
			w.searched = append(w.searched, title.Episode)
			return []core.Release{packFor(title.Episode, hash)}, nil
		}
	}
	none := func(w *seasonShow) {
		w.Search = func(_ context.Context, title *core.Title, _ core.KeepAsker) ([]core.Release, error) {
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
		name  string
		run   func(w *seasonShow) keep.Job
		pick  bool
		shows string // of the title, which has no other release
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
		{name: "a single episode, there already", shows: "needs-you/nothing-added", run: func(w *seasonShow) keep.Job {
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
		{name: "a season's job", shows: "not-held/no-release", run: func(w *seasonShow) keep.Job { return w.run(w.NewPass(), w.give(4, fixtureHash)) }},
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
		for _, folder := range []string{"Harbour Lights", "3 Body Problem S01", "Harbour Lights/Season 1"} {
			t.Run(way.name+"/"+folder, func(t *testing.T) {
				w := newSeasonShow(t, 6, 6)
				w.files = files(folder)
				w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
					title := epTitle(key)
					title.SeasonTitle = seasonIn(folder)
					return title, nil
				}
				j := way.run(w)
				if b := w.binding(j); (b.HoldID != 0) != way.pick || way.pick && b.FilePath != folder+"/S01E04.mkv" {
					t.Fatalf("binding %+v, job %+v", b, j)
				}
				if way.shows == "" {
					return
				}
				for _, k := range must(w.Store.Page(t.Context(), 0, 1000, keep.Evidence{Configured: map[string]string{}})).Keeps {
					for _, r := range k.Rows {
						if r.TitleKey == j.TitleKey && (fmt.Sprint(r.State) != way.shows || len(j.Attempts) != 1 || j.Attempts[0].Outcome != keep.WrongFile || j.Adds != 0) {
							t.Errorf("shows %s, job %+v", r.State, j)
						}
					}
				}
			})
		}
	}
	for _, folder := range []string{"Harbour Lights", "3 Body Problem S01", "Harbour Lights/Season 1", "Signal", "Signal/Season 1"} {
		mine, title := strings.HasPrefix(folder, "Signal"), epTitle(core.EpisodeKey(2, 1, 4))
		title.SeasonTitle = seasonIn(folder)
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

// seasonIn is the folder for the season in folder, "" without one.
func seasonIn(folder string) string {
	_, season, _ := strings.Cut(folder, "/")
	return season
}

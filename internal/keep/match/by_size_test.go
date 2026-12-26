package match

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// named has the finder ask what every search asks of the name of a release.
func (w *postWorld) named() {
	s := resolver.New(nil, nil, store.OpenTest(w), config.Defaults(w.TempDir()), resolver.Options{})
	w.Cleanup(func() { s.Close() })
	w.known = func(ctx context.Context, t *core.Title, r core.Release) (core.Release, bool, error) {
		return s.KnownForKeep(ctx, t, r)
	}
	w.term()
}

// What a server has is found by the size of its file to the byte, on an account as in a stored NZB,
// also in one that was opened before. No year and no title in a name refuses that, only the number of
// another season or episode does.
func TestImportFindsWhatHasTheSize(t *testing.T) {
	const size = int64(5 << 30)
	signal := func(files ...string) (out []postedFile) {
		for n, name := range files {
			out = append(out, postedFile{name, 11 + int64(n)})
		}
		return out
	}
	of := func(name string) []postedFile { return []postedFile{{name, size}} }
	const post, pack = "A.Film.2020.1080p.WEB-DL.H.264-GRP", "Signal.S01.1080p.WEB-DL.H.264-GRP"
	yes := [3]bool{true, true, true}
	for _, tc := range []struct {
		name  string
		show  bool
		post  string
		files []postedFile
		want  [3]bool // which of the three episodes; the first for a film
	}{
		{"its name", false, post, of("A.Film.2020.1080p.mkv"), yes},
		{"a year of an edition", false, post, of("A.Film.2023.Remastered.1080p.mkv"), yes},
		{"the year of a collection", false, "A.Film.Collection.2015.1080p.BluRay-GRP", of("A.Film.Collection.2015/A.Film.mkv"), yes},
		{"a translation", false, "Ein.Film.2020.German.1080p-GRP", of("Ein.Film.mkv"), yes},
		{"another title", false, post, of("Tenet.2020.1080p.mkv"), yes},
		{"another title and year", false, "Different.Movie.2018.1080p.WEB-DL.H.264-GRP", of("Different.Movie.2018.1080p.mkv"), yes},
		{"hidden", false, "d41d8cd98f00b204e9800998ecf8427e", of("a8f5f167f44f4964e6c998dee827110c.mkv"), yes},
		{"another size", false, post, []postedFile{{"A.Film.2020.1080p.mkv", size + 1}}, [3]bool{}}, // but for a torrent's hash
		{"two of the size", false, post, []postedFile{{"A.Film.2020.mkv", size}, {"b.mkv", size}}, [3]bool{}},

		{"a pack", true, pack, signal("Signal.S01E01.mkv", "Signal.S01E02.mkv", "Signal.S01E03.mkv"), yes},
		{"names nobody knows, mixed", true, pack, signal("Signal.S01E01.mkv", "El.Signo.S01E02.mkv", "Het.Teken.S01E03.mkv"), yes},
		{"another show's name", true, "Other.Show.S01.1080p.WEB-DL.H.264-GRP", signal("Other.Show.S01E01.mkv", "Other.Show.S01E02.mkv", "Other.Show.S01E03.mkv"), yes},
		{"the file of another episode", true, pack, signal("Signal.S01E01.mkv", "Signal.S01E03.mkv", "Signal.S01E02.mkv"), [3]bool{true}},
		{"another number alone", true, pack, signal("01.mkv", "03.mkv", "02.mkv"), [3]bool{true}},
		{"another season's folder", true, pack, signal("Signal.S01/01.mkv", "Signal.S02/02.mkv", "Season 1/03.mkv"), [3]bool{true, false, true}},
	} {
		for _, how := range []string{"an NZB", "an NZB that was opened", "an account"} {
			t.Run(tc.name+", "+how, func(t *testing.T) {
				w := newPostWorld(t)
				w.signal(1)
				w.named()
				var c keep.ImportCopy
				if how == "an account" {
					var files []debrid.KeepFile
					for _, f := range tc.files {
						files = append(files, sized(f.name, f.size))
					}
					w.has(hashOf("a"), tc.post, files...)
					c = keep.ImportCopy{Hash: hashOf("a")}
				} else {
					c = fromUsenet(keep.ImportNZB{Key: w.post(tc.post, tc.files...)})
					if how != "an NZB" {
						check(t, w.Vault.SetLayout(t.Context(), vault.Key(c.NZBs[0].Key), vault.Layout{Container: "raw", Members: w.files[vault.Key(c.NZBs[0].Key)]}))
					}
				}
				at := func(key core.RatingKey, n int, want bool) {
					t.Helper()
					got := ""
					if h, err := w.Store.Find(t.Context(), key, keep.ScopeTitle, keep.AutoSlot); err == nil {
						if b := must(w.Store.Bindings(t.Context(), h.ID)); len(b) > 0 && b[0].HoldID != 0 {
							got = b[0].FilePath
						}
					}
					if want && got != tc.files[n].name || !want && got != "" {
						t.Errorf("%d has %q, want its file %t", key, got, want)
					}
				}
				if !tc.show {
					w.came[3] = c
					w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: size}))
					w.confirm("radarr", keep.ImportConfirm{})
					at(film, 0, tc.want[0] || tc.name == "another size" && how == "an account")
					return
				}
				w.shows[4] = nil
				for e := 1; e <= 3; e++ {
					w.shows[4], w.came[10+e] = append(w.shows[4], arrEpisode(1, e, true, 10+e)), c
				}
				w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1}}))
				w.confirm("sonarr", keep.ImportConfirm{})
				for e := 1; e <= 3; e++ {
					at(core.EpisodeKey(5, 1, e), e-1, tc.want[e-1])
				}
			})
		}
	}
}

// A layout of before does not say in which archive a file is, or where its size is from. What Usenet
// says of the posting now decides, and an archive's file is the one of that archive.
func TestImportTrustsNoOldLayout(t *testing.T) {
	const size = int64(5 << 30)
	for _, tc := range []struct {
		name string
		show bool
		copy keep.ImportCopy
		says []NZBVideo // of the size
		want string
	}{
		{"the file of the archive", false, keep.ImportCopy{Size: size}, []NZBVideo{{Post: 1, Member: "video.mkv", Name: "video.mkv", In: "a.rar", Size: size}}, "video.mkv"},
		{"in no archive with that name", false, keep.ImportCopy{Size: size}, []NZBVideo{{Post: 2, Member: "video.mkv", Name: "video.mkv", In: "b.rar", Size: size}}, ""},
		{"a size that no header says", false, keep.ImportCopy{Size: size}, nil, ""},
		{"a link to the file", false, keep.ImportCopy{NZBs: []keep.ImportNZB{{Post: 1, Member: "video.mkv"}}}, nil, "video.mkv"},
		{"a link to the other archive", false, keep.ImportCopy{NZBs: []keep.ImportNZB{{Post: 2, Member: "video.mkv"}}}, nil, ""},
		{"another season's archive", true, keep.ImportCopy{Size: size}, []NZBVideo{{Post: 1, Member: "video.mkv", Name: "video.mkv", In: "Signal.S02.rar", Size: size}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPostWorld(t)
			w.signal(1)
			w.named()
			key := w.post("Posting-GRP", postedFile{"a.rar", size}, postedFile{"b.rar", size})
			check(t, w.Vault.SetLayout(t.Context(), vault.Key(key), vault.Layout{Container: "rar", Members: []vault.Member{{Name: "video.mkv", Size: size, Stored: true, Extents: []vault.Extent{{File: 0, Size: size}}}}}))
			w.Usenet.Find = func(context.Context, *vault.Record, []int64) ([]NZBVideo, error) { return tc.says, nil }
			c := fromUsenet(keep.ImportNZB{Key: key})
			if len(tc.copy.NZBs) > 0 {
				c.NZBs[0].Post, c.NZBs[0].Member = tc.copy.NZBs[0].Post, tc.copy.NZBs[0].Member
			}
			w.came[3], w.came[11] = c, c
			title := film
			if tc.show {
				title = core.EpisodeKey(5, 1, 1)
				one := arrEpisode(1, 1, true, 11)
				w.shows[4] = []keep.ImportEpisode{one}
				w.sizes = map[int]int64{11: size}
				w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1}}))
				w.confirm("sonarr", keep.ImportConfirm{})
			} else {
				w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: tc.copy.Size}))
				w.confirm("radarr", keep.ImportConfirm{})
			}
			got := ""
			if k, err := w.Store.Find(t.Context(), title, keep.ScopeTitle, keep.AutoSlot); err == nil {
				if b := must(w.Store.Bindings(t.Context(), k.ID)); len(b) > 0 && b[0].HoldID != 0 {
					got = b[0].FilePath
				}
			}
			if got != tc.want {
				t.Errorf("%q, want %q", got, tc.want)
			}
		})
	}
}

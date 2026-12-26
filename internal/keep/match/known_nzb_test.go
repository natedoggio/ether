package match

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/vault"
)

// postWorld is an arrWorld with Usenet, and NZBs in its vault that nobody opened yet.
type postWorld struct {
	*arrWorld
	files   map[vault.Key][]vault.Member
	learned []string // the files that Usenet was asked for, in turn
	set     string
	playing bool
	older   bool
	down    error // why no layout can be read
	serves  bool  // and it is not the providers
	plays   func(file string) bool
	about   bool // the sizes in a posting's list are estimates
	read    int  // how often a posting's list was read
	refuses map[core.RatingKey]bool
}

func newPostWorld(t *testing.T) *postWorld {
	w := &postWorld{arrWorld: newArrWorld(t), files: map[vault.Key][]vault.Member{}, set: "set"}
	w.Usenet = &Usenet{
		Set: func() string { return w.set }, Playing: func() bool { return w.playing }, Serves: func() bool { return w.serves },
		Known: func(context.Context) (bool, error) { return !w.older, nil },
		// One episode of a pack at a time, as the stream engine does, or all that is posted.
		Layout: func(ctx context.Context, rec *vault.Record, r core.Release, file string, yield func() bool) (*vault.Layout, string, error) {
			if lane.Of(ctx).Lane != lane.BackgroundKept {
				t.Error("not in Keep's lane")
			}
			if w.plays != nil {
				w.playing = w.plays(file)
			}
			switch {
			case yield():
				return nil, "", core.ErrPlaybackFirst
			case w.down != nil:
				return nil, "", w.down
			}
			l := &vault.Layout{Container: "raw"}
			for _, m := range w.files[vault.ContentKey(rec.NZB)] {
				if file != "" && m.Name != file || r.Target != nil && r.Target.Episode > 0 && !strings.Contains(m.Name, fmt.Sprintf("E%02d", r.Target.Episode)) {
					continue
				}
				w.learned = append(w.learned, m.Name)
				l.Members = append(l.Members, m)
			}
			if len(l.Members) == 0 {
				return nil, keep.NZBWrongFile, core.ErrNotAvailable
			}
			return l, "", nil
		},
		Videos: func(_ context.Context, rec *vault.Record) (out []NZBVideo, _ error) {
			if w.read++; w.down != nil {
				return nil, w.down
			}
			for _, m := range w.files[vault.ContentKey(rec.NZB)] {
				v := NZBVideo{Post: m.Extents[0].File + 1, Name: m.Name, Size: m.Size, About: w.about}
				if w.about {
					v.Size += m.Size / 50
				}
				if m.PrefixHash == "packed" {
					v.Post, v.Member = 1, m.Name
				}
				out = append(out, v)
			}
			return out, nil
		},
	}
	w.noFetch()
	w.term()
	return w
}

// noFetch: an import downloads nothing, and asks for no article to prove a copy.
func (w *postWorld) noFetch() {
	w.Usenet.Fetch = func(context.Context, core.Release) (vault.Key, error) {
		w.Error("a download")
		return "", errors.New("no")
	}
	w.Usenet.Check = func(context.Context, *vault.Record, vault.Member) (core.CopyResult, error) {
		w.Error("a check")
		return core.CopyResult{}, errors.New("no")
	}
}

type postedFile struct {
	name string
	size int64
}

// post has an NZB in the vault with these files.
func (w *postWorld) post(name string, files ...postedFile) string {
	w.Helper()
	var doc strings.Builder
	doc.WriteString(`<nzb>`)
	var members []vault.Member
	for i, f := range files {
		fmt.Fprintf(&doc, `<file subject="&quot;%s&quot; yEnc (1/1)" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">%d-%d@%s</segment></segments></file>`, f.name, i, f.size, name)
		members = append(members, vault.Member{Name: f.name, Size: f.size, Stored: true, Extents: []vault.Extent{{File: i, Size: f.size}}})
	}
	doc.WriteString(`</nzb>`)
	key := must(w.Vault.Put(w.Context(), vault.PutRequest{Release: core.Release{ID: name, IndexerID: "news", Name: name}, NZB: []byte(doc.String()), Private: true}))
	w.files[key] = members
	return string(key)
}

// packed is post with the files in archives that all begin in the first posted file.
func (w *postWorld) packed(name string, files ...postedFile) string {
	key := w.post(name, files...)
	for i := range w.files[vault.Key(key)] {
		w.files[vault.Key(key)][i].PrefixHash = "packed"
	}
	return key
}

func (w *postWorld) members(key string) (names []string) {
	w.Helper()
	rec, _, err := vault.ReadRecordFrame(w.Context(), w.Vault, vault.Key(key))
	if check(w.T, err); rec.Layout != nil {
		for _, m := range rec.Layout.Members {
			names = append(names, m.Name)
		}
	}
	slices.Sort(names)
	return names
}

func fromUsenet(nzbs ...keep.ImportNZB) keep.ImportCopy {
	return keep.ImportCopy{Other: true, NZBs: nzbs}
}

// Which file it is Ether's own download says, else its size. What cannot be proven is left out,
// and searched for only if a person said so. Nobody is asked for an article of the copy.
func TestImportFindsTheNZB(t *testing.T) {
	const size = int64(5 << 30)
	theFilm, sample := postedFile{"a.film.mkv", size}, postedFile{"sample.mkv", 9}
	for _, tc := range []struct {
		name  string
		size  int64 // that the server says; 0 for a file that names another
		setup func(w *postWorld) []keep.ImportNZB
		file  string // "" for none
	}{
		{"by its size", size, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm, sample)}}
		}, "a.film.mkv"},
		{"by the posted file", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm, sample), Post: 2}}
		}, "sample.mkv"},
		{"by its name in an archive", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.packed("one", theFilm, sample), Post: 1, Member: "a.film.mkv"}}
		}, "a.film.mkv"},
		{"by its name in an archive that it is only in later volumes of", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.packed("one", sample, theFilm), Post: 1, Member: "a.film.mkv"}}
		}, "a.film.mkv"},
		{"two archives with a member of that name", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.packed("one", theFilm, theFilm), Post: 1, Member: "a.film.mkv"}}
		}, ""},
		{"by its size in an archive", size, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.packed("one", sample, theFilm)}}
		}, "a.film.mkv"},
		{"by an estimate of its size, and the size", size, func(w *postWorld) []keep.ImportNZB {
			w.about = true
			return []keep.ImportNZB{{Key: w.post("one", theFilm, sample)}}
		}, "a.film.mkv"},
		{"an estimate that fits, and another size", size + 1, func(w *postWorld) []keep.ImportNZB {
			w.about = true
			return []keep.ImportNZB{{Key: w.post("one", theFilm)}}
		}, ""},
		{"two whose estimates fit", size, func(w *postWorld) []keep.ImportNZB {
			w.about = true
			return []keep.ImportNZB{{Key: w.post("one", theFilm, postedFile{"b.film.mkv", size + 1})}}
		}, ""},
		{"a size that nobody says", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm)}}
		}, ""},
		{"another size", size + 1, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm)}}
		}, ""},
		{"two of that size", size, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm, postedFile{"b.film.mkv", size})}}
		}, ""},
		{"a file that is not in it", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm), Post: 7}}
		}, ""},
		{"two NZBs that have it", size, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm)}, {Key: w.post("two", theFilm)}}
		}, ""},
		{"two NZBs, and one has it", size, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", sample)}, {Key: w.post("two", theFilm)}}
		}, "a.film.mkv"},
		{"an NZB that is not there", size, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: "nzb:gone"}}
		}, ""},
		{"a dead one", size, func(w *postWorld) []keep.ImportNZB {
			key := w.post("one", theFilm)
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE vault_releases SET health=? WHERE key=?`, vault.HealthDead, key))
			return []keep.ImportNZB{{Key: key}}
		}, ""},
		{"one the title cannot have", size, func(w *postWorld) []keep.ImportNZB {
			key := w.post("one", theFilm)
			w.barred[key] = true
			return []keep.ImportNZB{{Key: key}}
		}, ""},
		{"no Usenet providers", size, func(w *postWorld) []keep.ImportNZB {
			w.set = ""
			return []keep.ImportNZB{{Key: w.post("one", theFilm)}}
		}, ""},
	} {
		for _, again := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, searched for %t", tc.name, again), func(t *testing.T) {
				w := newPostWorld(t)
				nzbs := tc.setup(w)
				w.came[3] = fromUsenet(nzbs...)
				w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: tc.size}))
				w.confirm("radarr", keep.ImportConfirm{Usenet: again})
				want := map[bool]string{false: "not kept", true: "missing"}[again]
				if tc.file != "" {
					want = nzbs[len(nzbs)-1].Key
				}
				if got := w.of(film); got != want || w.left("radarr") != 0 {
					t.Fatalf("got %s, want %s, %d left", got, want, w.left("radarr"))
				}
				if tc.file == "" {
					return
				}
				b := must(w.Store.Bindings(t.Context(), must(w.Store.Find(t.Context(), film, keep.ScopeTitle, keep.AutoSlot)).ID))[0]
				c, _, ok, err := w.Store.NextNZBCheck(t.Context(), w.set)
				if check(t, err); b.FilePath != tc.file || !ok || c.File != tc.file || c.Asked != keep.NZBUnasked || !c.State.Whole {
					t.Errorf("has %s, next to be asked for is %+v", b.FilePath, c)
				}
			})
		}
	}
}

// An NZB with several episodes: which files it has is learned for all of them before one is
// proven, and what was known before stays. An episode whose copy cannot be proven is switched off,
// and the others come.
func TestImportShowFromUsenet(t *testing.T) {
	pack := []postedFile{{"Signal.S01E01.mkv", 11}, {"Signal.S01E02.mkv", 12}, {"Signal.S01E03.mkv", 13}}
	for _, tc := range []struct {
		name    string
		known   []int // which of them its layout names before
		came    func(w *postWorld, key string)
		as      keep.ImportConfirm
		want    [3]string // "" for the pack
		learned int
	}{
		{"by their sizes", nil, nil, keep.ImportConfirm{}, [3]string{}, 3},
		{"one was played before", []int{1}, nil, keep.ImportConfirm{}, [3]string{}, 2},
		{"one cannot be proven", nil, func(w *postWorld, key string) { w.came[13] = fromUsenet(keep.ImportNZB{Key: "nzb:gone"}) }, keep.ImportConfirm{}, [3]string{"", "", "not kept"}, 2},
		{"none can be proven", nil, func(w *postWorld, _ string) {
			for file := range w.came {
				w.came[file] = fromUsenet(keep.ImportNZB{Key: "nzb:gone"})
			}
		}, keep.ImportConfirm{}, [3]string{"not kept", "not kept", "not kept"}, 0},
		{"one cannot be proven, and is searched for", nil, func(w *postWorld, key string) { w.came[13] = fromUsenet(keep.ImportNZB{Key: "nzb:gone"}) }, keep.ImportConfirm{Usenet: true}, [3]string{"", "", " "}, 2},
		{"two of one size, by their names", nil, func(w *postWorld, _ string) {
			key := w.post("Signal.S01.2160p.WEB-DL-GRP", postedFile{"Signal.S01E02.mkv", 11}, postedFile{"Signal.S01E01.mkv", 11}, postedFile{"Signal.S01E03.mkv", 13})
			for file := range w.came {
				w.came[file] = fromUsenet(keep.ImportNZB{Key: key})
			}
			w.sizes = map[int]int64{12: 11}
		}, keep.ImportConfirm{}, [3]string{"+", "+", "+"}, 3},
		{"two files that would be one", nil, func(w *postWorld, key string) {
			w.sizes, w.came[12] = map[int]int64{12: 11}, fromUsenet(keep.ImportNZB{Key: key, Post: 1})
		}, keep.ImportConfirm{}, [3]string{"not kept", "not kept", ""}, 2},
		{"the size of another episode", nil, func(w *postWorld, _ string) {
			w.sizes = map[int]int64{11: 12, 12: 11}
		}, keep.ImportConfirm{}, [3]string{"not kept", "not kept", ""}, 1},
		{"one is on an account", nil, func(w *postWorld, _ string) {
			w.has(hashOf("a"), "Signal.S01E03", sized("Signal.S01E03.mkv", 13))
			w.came[13] = keep.ImportCopy{Hash: hashOf("a")}
		}, keep.ImportConfirm{}, [3]string{"", "", hashOf("a")}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPostWorld(t)
			w.signal(1)
			key := w.post("Signal.S01.1080p.WEB-DL-GRP", pack...)
			var l vault.Layout
			for _, n := range tc.known {
				l.Container, l.Members = "raw", append(l.Members, w.files[vault.Key(key)][n])
			}
			if tc.known != nil {
				check(t, w.Vault.SetLayout(t.Context(), vault.Key(key), l))
			}
			w.shows[4] = nil
			for e := 1; e <= 3; e++ {
				w.shows[4] = append(w.shows[4], arrEpisode(1, e, true, 10+e))
				w.came[10+e] = fromUsenet(keep.ImportNZB{Key: key})
			}
			if tc.came != nil {
				tc.came(w, key)
			}
			w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1}}))
			w.confirm("sonarr", tc.as)
			for e := 1; e <= 3; e++ {
				if got, want := w.of(core.EpisodeKey(5, 1, e)), strings.TrimSpace(cmp.Or(tc.want[e-1], key)); got != want && !(want == "+" && strings.HasPrefix(got, "nzb:")) {
					t.Errorf("episode %d: %q, want %q", e, got, want)
				} else if strings.HasPrefix(got, "nzb:") {
					b := must(w.Store.Bindings(t.Context(), must(w.Store.Find(t.Context(), core.EpisodeKey(5, 1, e), keep.ScopeTitle, keep.AutoSlot)).ID))[0]
					if b.FilePath != pack[e-1].name {
						t.Errorf("episode %d is %s", e, b.FilePath)
					}
				}
			}
			if w.left("sonarr") != 0 || len(w.learned) != tc.learned {
				t.Errorf("%d left, learned %v", w.left("sonarr"), w.learned)
			}
			must(w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot)) // the show is kept
			if names := w.members(key); tc.learned > 0 && tc.want[2] != "+" && len(names) == 0 {
				t.Errorf("the NZB names %v", names)
			}
		})
	}
}

// An episode from Usenet is on for nothing but its copy: whatever comes between its keep and the
// binding, it is off once the import lets go of the show, and the others keep theirs. A person
// can have had it searched for.
func TestImportSwitchesOffWhatIsNotBound(t *testing.T) {
	one, two, three := core.EpisodeKey(5, 1, 1), core.EpisodeKey(5, 1, 2), core.EpisodeKey(5, 1, 3)
	for _, tc := range []struct {
		name   string
		change func(w *postWorld, key string)
		kept   func(w *postWorld, key string) // once the show is kept
		want   map[core.RatingKey]string      // "" for the pack
	}{
		{"a refusal as it is bound", nil, func(w *postWorld, _ string) { w.refuses[two] = true }, map[core.RatingKey]string{one: "", two: "not kept"}},
		{"one half of a file with two episodes", func(w *postWorld, _ string) {
			key := w.post("Signal.S01E01E02.1080p.WEB-DL-GRP", postedFile{"Signal.S01E01E02.mkv", 11})
			w.shows[4][1].File, w.came[11] = 11, fromUsenet(keep.ImportNZB{Key: key})
		}, func(w *postWorld, _ string) { w.refuses[one] = true }, map[core.RatingKey]string{one: "not kept", two: "+"}},
		{"its NZB goes meanwhile", nil, func(w *postWorld, key string) {
			must(dbOf(w.Store).ExecContext(w.Context(), `UPDATE vault_releases SET health=? WHERE key=?`, vault.HealthDead, key))
			w.refuses[one], w.refuses[two] = true, true
		}, map[core.RatingKey]string{one: "not kept", two: "not kept"}},
		{"the catalogue learns of it later", func(w *postWorld, _ string) {
			w.shows[4] = append(w.shows[4], arrEpisode(1, 3, true, 13))
			w.came[13] = fromUsenet(keep.ImportNZB{Key: "nzb:gone"})
		}, nil, map[core.RatingKey]string{one: "", two: "", three: "not kept"}},
	} {
		for _, again := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, searched for %t", tc.name, again), func(t *testing.T) {
				w, now := newPostWorld(t), executionTime
				w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
				w.refuses = map[core.RatingKey]bool{}
				w.Bars = func(key core.RatingKey, _ core.Release) bool { return w.refuses[key] }
				w.term()
				w.signal(1)
				w.episodes.Order.Source = core.MetadataTVDB
				whole := w.episodes
				key := w.post("Signal.S01.1080p.WEB-DL-GRP", postedFile{"Signal.S01E01.mkv", 11}, postedFile{"Signal.S01E02.mkv", 12})
				w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12)}
				w.came[11], w.came[12] = fromUsenet(keep.ImportNZB{Key: key}), fromUsenet(keep.ImportNZB{Key: key})
				if tc.change != nil {
					tc.change(w, key)
				}
				w.episodes.Episodes = slices.DeleteFunc(slices.Clone(whole.Episodes), func(e core.ListedEpisode) bool { return e.Key == three })
				w.arrWorld.lists = func() error {
					if _, err := w.Store.Find(w.Context(), arrShow, keep.ScopeShow, keep.AutoSlot); err == nil && tc.kept != nil {
						tc.kept(w, key)
					}
					return nil
				}
				w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1}}))
				w.confirm("sonarr", keep.ImportConfirm{Usenet: again})
				for range 25 {
					now = now.Add(11 * time.Minute)
					w.next()
				}
				if w.left("sonarr") != 0 {
					t.Fatal("it does not end")
				}
				w.episodes, w.arrWorld.lists = whole, func() error { return nil }
				k := must(w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot))
				for done := false; !done; {
					var err error
					_, done, err = w.Store.ReconcileShow(t.Context(), k.ID, w.turn.Episodes, 100)
					check(t, err)
				}
				for key, want := range tc.want {
					got := w.of(key)
					if want == "not kept" && again {
						want = "" // and searched for by the show
					} else if want != "not kept" && got != "" && got != "not kept" {
						want = got
					}
					if got != want {
						t.Errorf("episode %d: %q, want %q", key.Episode(), got, want)
					}
				}
			})
		}
	}
}

// Somebody who plays, an outage and an older server use up no try, however long they last, and
// over a new leader. What was learned until then stays.
func TestImportWaitsForUsenet(t *testing.T) {
	for _, tc := range []struct {
		name     string
		on, off  func(w *postWorld)
		waitsFor []string
	}{
		{"somebody plays", func(w *postWorld) { w.playing = true }, func(w *postWorld) { w.playing = false }, nil},
		{"somebody begins to play", func(w *postWorld) { w.plays = func(file string) bool { return len(w.learned) > 0 } }, func(w *postWorld) { w.plays, w.playing = nil, false }, nil},
		{"no provider answers", func(w *postWorld) { w.down = errDown }, func(w *postWorld) { w.down = nil }, []string{keep.UsenetProvider}},
		{"an older server", func(w *postWorld) { w.older = true }, func(w *postWorld) { w.older = false }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, now := newPostWorld(t), executionTime
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			w.signal(1)
			key := w.post("Signal.S01.1080p.WEB-DL-GRP", postedFile{"Signal.S01E01.mkv", 11}, postedFile{"Signal.S01E02.mkv", 12})
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12)}
			w.came[11], w.came[12] = fromUsenet(keep.ImportNZB{Key: key}), fromUsenet(keep.ImportNZB{Key: key})
			w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1}}))
			tc.on(w)
			w.confirm("sonarr", keep.ImportConfirm{})
			for turn := range 25 {
				sum := must(w.service.Import(t.Context(), arrOwner, "sonarr", keep.ImportConfirm{}))
				if sum.Titles != 1 || sum.Waits != 1 || !slices.Equal(sum.WaitsFor, tc.waitsFor) {
					t.Fatalf("after %d: %+v", turn, sum)
				}
				if now = now.Add(11 * time.Minute); turn == 12 {
					w.term()
				}
				w.next()
			}
			tc.off(w)
			now = now.Add(7 * time.Hour) // it waits longer each time, and never as long as that
			w.next()
			for e := 1; e <= 2; e++ {
				if got := w.of(core.EpisodeKey(5, 1, e)); got != key {
					t.Errorf("episode %d: %q", e, got)
				}
			}
			if len(w.learned) != 2 { // each once
				t.Errorf("learned %v", w.learned)
			}
		})
	}
}

// Providers that never answer again are named for as long as titles wait for them. A person has
// two ways out, and neither has anything searched for: to end the import, which forgets the
// titles that wait, and to take the providers away, after which their copies are none.
func TestImportEndsWithoutUsenet(t *testing.T) {
	for _, ends := range []bool{true, false} {
		w, now := newPostWorld(t), executionTime
		w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
		w.signal(1)
		w.has(hashOf("a"), "Signal.S01E01", sized("Signal.S01E01.mkv", 11))
		w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12)}
		w.came[3], w.came[11] = fromUsenet(keep.ImportNZB{Key: w.post("one", postedFile{"a.film.mkv", 9})}), keep.ImportCopy{Hash: hashOf("a")}
		w.came[12] = fromUsenet(keep.ImportNZB{Key: w.post("two", postedFile{"Signal.S01E02.mkv", 12})})
		w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
		w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1}}))
		w.down = errDown
		w.confirm("radarr", keep.ImportConfirm{})
		w.confirm("sonarr", keep.ImportConfirm{})
		for range 200 { // a day
			now = now.Add(11 * time.Minute)
			w.next()
		}
		for _, source := range []string{"radarr", "sonarr"} {
			if sum := must(w.service.Import(t.Context(), arrOwner, source, keep.ImportConfirm{})); sum.Waits != 1 || !slices.Equal(sum.WaitsFor, []string{keep.UsenetProvider}) {
				t.Errorf("%s: %+v", source, sum)
			}
			if ends {
				check(t, w.service.StopImport(t.Context(), arrOwner, source))
			}
		}
		if !ends {
			w.set = ""
			check(t, w.turn.AccountsEdited(t.Context()))
		}
		w.next()
		first, second := w.of(core.EpisodeKey(5, 1, 1)), w.of(core.EpisodeKey(5, 1, 2))
		if want := map[bool]string{true: "not kept", false: hashOf("a")}[ends]; first != want || second != "not kept" || w.of(film) != "not kept" {
			t.Errorf("ended %t: %s, %s, %s", ends, first, second, w.of(film))
		}
		if n := w.left("radarr") + w.left("sonarr"); n != 0 {
			t.Errorf("ended %t: %d are left", ends, n)
		}
	}
}

// If the providers answer and the NZB cannot be read, that is its own fault: it is tried as
// often as anything else that fails, and then left out.
func TestImportGoesOnWithoutOneNZB(t *testing.T) {
	w, now := newPostWorld(t), executionTime
	w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
	w.down, w.serves = errDown, true
	w.came[3] = fromUsenet(keep.ImportNZB{Key: w.post("one", postedFile{"a.film.mkv", 9})})
	w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
	w.confirm("radarr", keep.ImportConfirm{})
	turns := 1
	for ; w.left("radarr") > 0 && turns < 30; turns++ {
		now = now.Add(11 * time.Minute)
		w.next()
	}
	if got := w.of(film); got != "not kept" || turns != 10 {
		t.Errorf("%s after %d turns", got, turns)
	}
}

// A copy from Usenet comes into the version that is named, new or beside another.
func TestImportNZBIntoAVersion(t *testing.T) {
	w := newPostWorld(t)
	w.several()
	a := hashOf("a")
	w.has(a, "A.Film", sized("a.film.mkv", 8))
	key := w.post("one", postedFile{"a.film.mkv", 9})
	w.came[2], w.came[3] = keep.ImportCopy{Hash: a}, fromUsenet(keep.ImportNZB{Key: key})
	w.into("hd", "", keep.ImportConfirm{}, arrFilm(7, 70, true, keep.ImportCopy{File: 2, Size: 8}))
	w.into("uhd", "v_1", keep.ImportConfirm{}, arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}), arrFilm(8, 71, false, keep.ImportCopy{File: 3, Size: 9}))
	if got, want := w.kept(), "film chosen, auto HD a, v_1 4K n\nfilm chosen, v_1 4K n!"; got != want {
		t.Errorf("got\n%s, want\n%s", got, want)
	}
}

// The NZBs that an import can bind a title to stay in the vault, also with another leader, until
// the import ends or drops the title.
func TestImportKeepsItsNZBsInTheVault(t *testing.T) {
	for _, ends := range []bool{false, true} {
		w := newPostWorld(t)
		key := w.post("one", postedFile{"a.film.mkv", 9})
		w.came[3] = fromUsenet(keep.ImportNZB{Key: key})
		w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
		if ends {
			check(t, w.service.StopImport(t.Context(), arrOwner, "radarr"))
		}
		w.Vault.(vault.Capper).SetCapBytes(1)
		w.post("two", postedFile{"b.film.mkv", 9})
		w.post("three", postedFile{"c.film.mkv", 9})
		_, err := w.Vault.Entry(t.Context(), vault.Key(key))
		if gone := errors.Is(err, vault.ErrNotFound); gone != ends {
			t.Fatalf("it ends %t: %v", ends, err)
		}
		if !ends {
			w.confirm("radarr", keep.ImportConfirm{})
			if got := w.of(film); got != key {
				t.Errorf("got %s", got)
			}
		}
	}
}

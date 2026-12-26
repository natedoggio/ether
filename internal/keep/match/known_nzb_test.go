package match

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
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
				if file != "" && path.Base(m.Name) != path.Base(file) || file == "" && r.Target != nil && r.Target.Episode > 0 && !strings.Contains(m.Name, fmt.Sprintf("E%02d", r.Target.Episode)) {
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
		Find: func(_ context.Context, rec *vault.Record, sizes []int64) (out []NZBVideo, _ error) {
			if w.down != nil {
				return nil, w.down
			}
			for _, m := range w.files[vault.ContentKey(rec.NZB)] {
				v := NZBVideo{Post: m.Extents[0].File + 1, Name: m.Name, Size: m.Size}
				if m.PrefixHash == "packed" {
					v.Post, v.Member = 1, m.Name
				}
				if slices.Contains(sizes, m.Size) {
					out = append(out, v)
				}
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

// nzb is an NZB with these files, and its key once it is stored.
func (w *postWorld) nzb(name string, files ...postedFile) (string, vault.Key) {
	var doc strings.Builder
	doc.WriteString(`<nzb>`)
	var members []vault.Member
	for i, f := range files {
		fmt.Fprintf(&doc, `<file subject="&quot;%s&quot; yEnc (1/1)" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">%d-%d@%s</segment></segments></file>`, f.name, i, f.size, name)
		members = append(members, vault.Member{Name: f.name, Size: f.size, Stored: true, Extents: []vault.Extent{{File: i, Size: f.size}}})
	}
	doc.WriteString(`</nzb>`)
	key := vault.ContentKey(must(nzb.Parse([]byte(doc.String()))))
	w.files[key] = members
	return doc.String(), key
}

// post has an NZB in the vault with these files.
func (w *postWorld) post(name string, files ...postedFile) string {
	w.Helper()
	doc, _ := w.nzb(name, files...)
	return string(must(w.Vault.Put(w.Context(), vault.PutRequest{Release: core.Release{ID: name, IndexerID: "news", Name: name}, NZB: []byte(doc), Private: true})))
}

// packed is post with the files in one archive, the first posted file.
func (w *postWorld) packed(name string, files ...postedFile) string {
	key := w.post(name, postedFile{name + ".rar", 1})
	w.files[vault.Key(key)] = nil
	for _, f := range files {
		w.files[vault.Key(key)] = append(w.files[vault.Key(key)], vault.Member{Name: f.name, Size: f.size, Stored: true, PrefixHash: "packed", Extents: []vault.Extent{{File: 0, Size: f.size}}})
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

// Which file it is its size says, or for one without a size Ether's own record. What cannot be proven is left out,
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
		{"no size, and Ether's record names the file", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", sample, theFilm), Post: 2}}
		}, "a.film.mkv"},
		{"no size, and Ether's record names it in an archive", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.packed("one", sample, theFilm), Post: 1, Member: "a.film.mkv"}}
		}, "a.film.mkv"},
		{"no size, and only the server's grab", 0, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm)}}
		}, ""},
		{"by its size in an archive", size, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.packed("one", sample, theFilm)}}
		}, "a.film.mkv"},
		{"another size", size + 1, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm)}}
		}, ""},
		{"two of that size", size, func(w *postWorld) []keep.ImportNZB {
			return []keep.ImportNZB{{Key: w.post("one", theFilm, postedFile{"b.film.mkv", size})}}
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

// A strict pin on what an indexer lists stands above what an import has from another one: the
// title gets the pinned one, with no download if that listing's NZB is stored, and one if not.
func TestImportUnderAStrictPin(t *testing.T) {
	theFilm := postedFile{"a.film.mkv", 9}
	cfg := config.Defaults(t.TempDir())
	cfg.Quality.Profiles = []core.QualityProfile{{Name: "HD"}}
	for _, tc := range []struct {
		name      string
		same      bool // both indexers have one and the same NZB
		stored    bool // under the name of the pinned listing
		downloads int
	}{
		{"one NZB, stored under both names", true, true, 0},
		{"one NZB, stored under the other name alone", true, false, 1},
		{"another NZB, which is stored too", false, true, 0},
		{"another NZB, which is not stored", false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPostWorld(t)
			indexers := newznab.NewManager(dbOf(w.Store), []config.Indexer{{ID: "listed", Name: "Listed", URL: "https://listed.example", APIKey: "secret", Enabled: true}, {ID: "news", Name: "News", URL: "https://news.example", APIKey: "secret", Enabled: true}}, newznab.Options{Vault: w.Vault})
			t.Cleanup(indexers.Close)
			pins := resolver.New(nil, nil, dbOf(w.Store), cfg, resolver.Options{NZBOffer: indexers.OfferOf})
			t.Cleanup(func() { _ = pins.Close() })
			pinned := core.Release{ID: "p", IndexerID: "listed", Name: "A.Film.2020.1080p", Private: true, GUID: "https://listed.example/details/p", NZBURL: "https://listed.example/api?t=get&id=p"}
			must(pins.Pin(t.Context(), film, "", pinned, ""))
			w.Bars, w.MayCome = pins.KeepBars, pins.KeepMayCome
			w.known = func(_ context.Context, title *core.Title, r core.Release) (core.Release, bool, error) {
				return r, !pins.KeepBars(title.Key, r), nil
			}
			w.term()

			key := w.post("one", theFilm)
			doc, want := w.nzb(map[bool]string{true: "one", false: "two"}[tc.same], theFilm)
			if (string(want) == key) != tc.same {
				t.Fatalf("the NZBs are %s and %s", key, want)
			}
			put := func() vault.Key {
				return must(w.Vault.Put(t.Context(), vault.PutRequest{Release: pinned, NZB: []byte(doc), Private: true}))
			}
			if tc.stored {
				put()
			}
			w.came[3] = fromUsenet(keep.ImportNZB{Key: key})
			w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: theFilm.size}))
			w.confirm("radarr", keep.ImportConfirm{Usenet: true})
			if got := w.of(film); got != "missing" {
				t.Fatalf("after the import it has %s", got)
			}

			downloads := 0
			w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{pinned}, nil
			}
			w.Usenet.Names, w.Usenet.Stored, w.Usenet.StoredAll = indexers.KeepNames, indexers.StoredNZB, indexers.StoredNZBs
			w.Usenet.Fetch = func(context.Context, core.Release) (vault.Key, error) { downloads++; return put(), nil }
			w.Usenet.Check = func(context.Context, *vault.Record, vault.Member) (core.CopyResult, error) {
				return core.CopyResult{Verdict: core.CopyOK, Asked: 1, Providers: w.set}, nil
			}
			j := must(w.Store.Jobs(t.Context(), must(w.Store.Find(t.Context(), film, keep.ScopeTitle, keep.AutoSlot)).ID))[0]
			if j = follow(t, w.Sources, j); j.Status != keep.JobDone || downloads != tc.downloads {
				t.Fatalf("%d downloads, want %d: %+v", downloads, tc.downloads, j)
			}
			b := must(w.Store.Bindings(t.Context(), j.KeepID))[0]
			if got := must(w.Store.Hold(t.Context(), b.HoldID)).ContentKey; got != string(want) || b.ReleaseID != pinned.ID {
				t.Errorf("it has %s of the release %s, want %s", got, b.ReleaseID, want)
			}
		})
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
		{"two of one size", nil, func(w *postWorld, _ string) {
			key := w.post("Signal.S01.2160p.WEB-DL-GRP", postedFile{"Signal.S01E02.mkv", 11}, postedFile{"Signal.S01E01.mkv", 11}, postedFile{"Signal.S01E03.mkv", 13})
			for file := range w.came {
				w.came[file] = fromUsenet(keep.ImportNZB{Key: key})
			}
			w.sizes = map[int]int64{12: 11}
		}, keep.ImportConfirm{}, [3]string{"not kept", "not kept", "+"}, 1},
		{"a file with the size of another's", nil, func(w *postWorld, key string) {
			w.sizes, w.came[12] = map[int]int64{12: 11}, fromUsenet(keep.ImportNZB{Key: key})
		}, keep.ImportConfirm{}, [3]string{"", "not kept", ""}, 2},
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

// At its end an import takes back the choices that it wrote and nothing else: what a person said
// since stays, whatever it is, and what was said before, also of an episode that the catalogue
// does not have for a while. Until then nothing of the show is searched for by itself.
func TestImportTakesBackOnlyItsOwnChoices(t *testing.T) {
	two := core.EpisodeKey(5, 1, 2)
	press := func(w *postWorld, on ...bool) {
		for _, on := range on {
			must(w.service.ChooseEpisode(w.Context(), arrOwner, arrShow, two, "", on))
		}
	}
	for _, tc := range []struct {
		name    string
		between func(w *postWorld)
		want    string
	}{
		{"nobody says anything", func(*postWorld) {}, "off"},
		{"a person switches it off and on", func(w *postWorld) { press(w, false, true) }, "on"},
		{"a person switches it on, as it is", func(w *postWorld) { press(w, true) }, "on"},
		{"a person switches it off", func(w *postWorld) { press(w, false) }, "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, now := newPostWorld(t), executionTime
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			w.signal(1)
			w.episodes.Order.Source = core.MetadataTVDB
			key := w.post("Signal.S01.1080p.WEB-DL-GRP", postedFile{"Signal.S01E01.mkv", 11}, postedFile{"Signal.S01E02.mkv", 12})
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12)}
			w.came[11], w.came[12] = fromUsenet(keep.ImportNZB{Key: key}), fromUsenet(keep.ImportNZB{Key: key})
			refused, once := map[core.RatingKey]bool{}, false
			w.Bars = func(key core.RatingKey, _ core.Release) bool { return refused[key] }
			w.term()
			w.lists = func() error {
				if k, err := w.Store.Find(w.Context(), arrShow, keep.ScopeShow, keep.AutoSlot); err == nil && !once {
					once, refused[two] = true, true
					if _, _, err := w.Store.ReconcileShow(t.Context(), k.ID, w.turn.Episodes, 100); err != nil {
						t.Error(err)
					}
					tc.between(w)
				}
				return nil
			}
			w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1}}))
			w.confirm("sonarr", keep.ImportConfirm{})
			for range 25 {
				now = now.Add(11 * time.Minute)
				w.next()
			}
			var choice string
			_ = dbOf(w.Store).QueryRowContext(t.Context(), `SELECT choice FROM keep_show_choices WHERE episode='tvdb:1012'`).Scan(&choice)
			if !once || w.left("sonarr") != 0 || choice != tc.want {
				t.Errorf("%q, want %q; %d left", choice, tc.want, w.left("sonarr"))
			}
		})
	}
}

// A person had an episode on, by itself, before a second server's import. The catalogue does not
// have it as the import begins: it stays on.
func TestImportLeavesAnEarlierChoice(t *testing.T) {
	w := newPostWorld(t)
	w.several()
	w.signal(2)
	whole := w.episodes
	k := must(w.Store.Add(t.Context(), keep.Keep{TitleKey: arrShow, Scope: keep.ScopeShow, Profile: "HD", Monitor: []byte(`{"seasons":[1],"future":false}`)}, keep.Reason{Reason: "owner", Source: "1"}))
	w.settle()
	must(w.service.ChooseEpisode(t.Context(), arrOwner, arrShow, core.EpisodeKey(5, 2, 1), "", true))
	key := w.post("Signal.S01.2160p.WEB-DL-GRP", postedFile{"Signal.S01E01.mkv", 11})
	w.came[11], w.came[21] = fromUsenet(keep.ImportNZB{Key: key}), fromUsenet(keep.ImportNZB{Key: "nzb:gone"})
	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 0), arrEpisode(1, 3, true, 0), arrEpisode(2, 1, true, 21)}
	w.episodes.Episodes = slices.DeleteFunc(slices.Clone(whole.Episodes), func(e core.ListedEpisode) bool { return e.Key == core.EpisodeKey(5, 2, 1) })
	w.into("uhd", "v_1", keep.ImportConfirm{Whole: true}, signalItem(true, keep.Policy{Seasons: []int{1}}))
	w.episodes = whole
	w.settle()
	var on int
	check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_show_choices WHERE show_id=? AND choice='on'`, k.ID).Scan(&on))
	if on != 1 {
		t.Errorf("%d on\n%s", on, w.kept())
	}
}

// A show that was kept before an import stays as it is in all that people said and have: an episode
// that is off stays off, also if there is a copy of it now, and one that has a copy keeps it, also
// if the catalogue does not have it for a while, over an interruption and a new leader.
func TestImportLeavesAKeptShowAsItIs(t *testing.T) {
	for _, stops := range []bool{false, true} {
		w, now := newPostWorld(t), executionTime
		w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
		w.several()
		w.signal(1)
		whole, a := w.episodes, hashOf("a")
		w.has(a, "Signal.S01.1080p", signalPack(1)...)
		w.shows[4] = nil
		for e := 1; e <= 3; e++ {
			w.shows[4], w.came[10+e] = append(w.shows[4], arrEpisode(1, e, true, 10+e)), keep.ImportCopy{Hash: a}
		}
		w.into("hd", "", keep.ImportConfirm{}, signalItem(true, keep.Policy{Seasons: []int{1}}))
		w.settle()
		must(w.service.ChooseEpisode(t.Context(), arrOwner, arrShow, core.EpisodeKey(5, 1, 2), "", false))
		w.settle()
		if got, want := w.kept(), "show, auto HD -\n1x1, auto HD a\n1x3, auto HD a"; got != want {
			t.Fatalf("before\n%s", got)
		}

		key := w.post("Signal.S01.2160p.WEB-DL-GRP", postedFile{"Signal.S01E01.mkv", 21}, postedFile{"Signal.S01E02.mkv", 22})
		w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 21), arrEpisode(1, 2, true, 22), arrEpisode(1, 3, true, 23)}
		w.came[21], w.came[22], w.came[23] = fromUsenet(keep.ImportNZB{Key: key}), fromUsenet(keep.ImportNZB{Key: key}), fromUsenet(keep.ImportNZB{Key: "nzb:gone"})
		w.episodes.Episodes = slices.DeleteFunc(slices.Clone(whole.Episodes), func(e core.ListedEpisode) bool { return e.Key == core.EpisodeKey(5, 1, 3) })
		stopped := !stops
		w.lists = func() error {
			var n int
			check(t, dbOf(w.Store).QueryRowContext(w.Context(), `SELECT COUNT(*) FROM keep_imports WHERE step=?`, keep.ImportKept).Scan(&n))
			if n > 0 && !stopped {
				stopped = true
				return errDown
			}
			return nil
		}
		check(t, w.service.BeginImport(t.Context(), arrOwner, "uhd", "v_1", []keep.ImportItem{signalItem(true, keep.Policy{Seasons: []int{1}})}))
		w.next()
		if sum := must(w.service.Import(t.Context(), arrOwner, "uhd", keep.ImportConfirm{})); sum.Off != 1 || sum.Added != 0 {
			t.Errorf("%d are said to stay off, %d to come", sum.Off, sum.Added)
		}
		check(t, w.service.ConfirmImport(t.Context(), arrOwner, "uhd", keep.ImportConfirm{Whole: true}))
		_, _, _ = w.turn.Next(t.Context())
		w.term()
		w.several()
		for range 25 {
			now = now.Add(11 * time.Minute)
			w.next()
		}
		w.episodes = whole
		w.settle()
		if n := w.left("uhd"); n != 0 || !stopped {
			t.Fatalf("%d are left, stopped %t", n, stopped)
		}
		var choice string
		check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT choice FROM keep_show_choices WHERE choice='off'`).Scan(&choice))
		if got, want := w.kept(), "show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K n\n1x3, auto HD a, v_1 4K -"; got != want || choice != "off" {
			t.Errorf("stopped %t: E02 is %s\n%s", stops, choice, got)
		}
	}
}

// An episode that the catalogue can tell only while its show is brought in is the server's by the id,
// whatever its date and the numbering that the show goes by: with its copy gone it is off.
func TestImportKnowsAnEpisodeThatComesLater(t *testing.T) {
	for _, order := range []core.MetadataSourceID{core.MetadataTVDB, core.MetadataTMDB} {
		w, now := newPostWorld(t), executionTime
		w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
		w.signal(1)
		w.episodes.Order.Source = order
		three := core.EpisodeKey(5, 1, 3)
		for i, e := range w.episodes.Episodes {
			if w.episodes.Episodes[i].IDs.TMDB = 9000 + int64(i); e.Key == three {
				w.episodes.Episodes[i].AirDate = e.AirDate.AddDate(0, 0, 3)
			}
		}
		whole := w.episodes
		key := w.post("Signal.S01.1080p.WEB-DL-GRP", postedFile{"Signal.S01E01.mkv", 11}, postedFile{"Signal.S01E02.mkv", 12})
		w.shows[4] = nil
		for e := 1; e <= 3; e++ {
			episode := arrEpisode(1, e, true, 10+e)
			episode.Aired = executionTime.AddDate(-1, 1, e).Format(time.DateOnly)
			w.shows[4], w.came[10+e] = append(w.shows[4], episode), fromUsenet(keep.ImportNZB{Key: key})
		}
		w.came[13] = fromUsenet(keep.ImportNZB{Key: "nzb:gone"})
		w.episodes.Episodes = slices.DeleteFunc(slices.Clone(whole.Episodes), func(e core.ListedEpisode) bool { return e.Key == three })
		stopped := false
		w.lists = func() error {
			if _, err := w.Store.Find(w.Context(), arrShow, keep.ScopeShow, keep.AutoSlot); err == nil && !stopped {
				stopped, w.episodes = true, whole
				return errDown
			}
			return nil
		}
		w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1}}))
		check(t, w.service.ConfirmImport(t.Context(), arrOwner, "sonarr", keep.ImportConfirm{}))
		for range 25 {
			_, _, _ = w.turn.Next(t.Context())
			now = now.Add(11 * time.Minute)
		}
		w.settle()
		if one, got := w.of(core.EpisodeKey(5, 1, 1)), w.of(three); !stopped || w.left("sonarr") != 0 || one != key || got != "not kept" {
			t.Errorf("%s: stopped %t, %d left, E01 %q, E03 %q", order, stopped, w.left("sonarr"), one, got)
		}
	}
}

// The show was begun by one import and another brought it a copy: what the first one takes back at
// its end is only what has a copy in no version.
func TestImportEndsAfterAnotherBroughtACopy(t *testing.T) {
	w := newPostWorld(t)
	w.several()
	w.signal(1)
	hd := w.post("Signal.S01.1080p.WEB-DL-GRP", postedFile{"Signal.S01E01.mkv", 11}, postedFile{"Signal.S01E02.mkv", 12})
	uhd := w.post("Signal.S01.2160p.WEB-DL-GRP", postedFile{"Signal.S01E01.mkv", 21}, postedFile{"Signal.S01E02.mkv", 22})
	for n := 1; n <= 2; n++ {
		w.came[10+n], w.came[20+n] = fromUsenet(keep.ImportNZB{Key: hd}), fromUsenet(keep.ImportNZB{Key: uhd})
	}
	first := keep.Policy{Seasons: []int{1}}
	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12)}
	w.begin("hd", signalItem(true, first))
	check(t, w.service.ConfirmImport(t.Context(), arrOwner, "hd", keep.ImportConfirm{}))
	w.lists = func() error {
		if _, err := w.Store.Find(w.Context(), arrShow, keep.ScopeShow, keep.AutoSlot); err == nil {
			return errDown
		}
		return nil
	}
	_, _, _ = w.turn.Next(t.Context()) // it is kept, and nothing is bound
	w.lists = func() error { return nil }
	w.term()
	w.several()
	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 21), arrEpisode(1, 2, true, 22)}
	w.into("uhd", "v_1", keep.ImportConfirm{Whole: true}, signalItem(true, first))
	w.lists = func() error { return errDown }
	check(t, w.service.StopImport(t.Context(), arrOwner, "hd"))
	for range 5 {
		_, _, _ = w.turn.Next(t.Context())
	}
	w.lists = func() error { return nil }
	w.settle()
	if got, want := w.kept(), "show chosen, auto HD -, v_1 4K -\n1x1, auto HD -, v_1 4K n\n1x2, auto HD -, v_1 4K n\n1x3, auto HD -, v_1 4K -"; got != want || w.left("hd")+w.left("uhd") != 0 {
		t.Errorf("%d and %d are left\n%s\nwant\n%s", w.left("hd"), w.left("uhd"), got, want)
	}
}

// What a person says while the copies are looked for stays, also if it is what was said before.
func TestImportLeavesAChoiceOfMeanwhile(t *testing.T) {
	w := newPostWorld(t)
	w.several()
	w.signal(1)
	two, first := core.EpisodeKey(5, 1, 2), keep.Policy{Seasons: []int{1}}
	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 0), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 0)}
	w.came[12] = fromUsenet(keep.ImportNZB{Key: "nzb:gone"})
	w.into("hd", "", keep.ImportConfirm{}, signalItem(true, first))
	w.settle()
	if got := w.of(two); got != "not kept" {
		t.Fatalf("E02 %q", got)
	}
	key := w.post("Signal.S01E02.2160p.WEB-DL-GRP", postedFile{"Signal.S01E02.mkv", 22})
	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 0), arrEpisode(1, 2, true, 22), arrEpisode(1, 3, true, 0)}
	w.came[22] = fromUsenet(keep.ImportNZB{Key: key})
	find, said := w.Usenet.Find, false
	w.Usenet.Find = func(ctx context.Context, rec *vault.Record, sizes []int64) ([]NZBVideo, error) {
		if !said {
			said = true
			for _, on := range []bool{true, false} {
				must(w.service.ChooseEpisode(w.Context(), arrOwner, arrShow, two, "", on))
			}
		}
		return find(ctx, rec, sizes)
	}
	w.into("uhd", "v_1", keep.ImportConfirm{Whole: true}, signalItem(true, first))
	w.settle()
	if got := w.of(two); !said || got != "not kept" {
		t.Errorf("said %t, E02 %q\n%s", said, got, w.kept())
	}
}

// A program that downloaded files for the server can give Ether their NZBs while the import waits
// for its confirmation. Then it goes by them as by those that were there before. Whoever confirms,
// ends or reads anew meanwhile is not overtaken.
func TestImportTakesNZBsLater(t *testing.T) {
	w := newPostWorld(t)
	w.signal(1)
	const size = int64(5 << 30)
	key := w.post("A.Film.2020-GRP", postedFile{"hidden.mkv", size})
	from := func(id string, at ...string) keep.ImportCopy {
		return keep.ImportCopy{Other: true, Download: id, At: keep.ImportPaths(at...)}
	}
	w.came[3] = from("nzo_1", "/mnt/dl/complete/A.Film/a.mkv.strm") // without a size only its .strm counts
	w.came[5] = from("nzo_3", "/mnt/dl/complete/B.Film/b.mkv.strm")
	w.came[4] = fromUsenet(keep.ImportNZB{Key: key}) // one that is stored needs nobody
	w.came[4] = keep.ImportCopy{Other: true, Download: "nzo_2", At: []string{"/x"}, NZBs: w.came[4].NZBs}
	link := arrFilm(7, 70, true, keep.ImportCopy{File: 3, At: []string{"/mnt/mount/a.mkv"}})
	items := []keep.ImportItem{link, arrFilm(8, 71, true, keep.ImportCopy{File: 4, Size: 9}), arrFilm(9, 72, true, keep.ImportCopy{File: 5, Size: 9, At: []string{"/mnt/mount/b.mkv"}})}
	// The collections of a server and the films it has are no files.
	items = append(items, keep.ImportItem{Item: keep.CollectionItem(5), ImportTitle: keep.ImportTitle{Name: "Harbour", Collection: &keep.ImportCollection{TMDB: 5}}},
		keep.ImportItem{Item: keep.ImportLibraryItem, ImportTitle: keep.ImportTitle{Library: []int64{70, 71}}})
	if sum := w.begin("radarr", items...); sum.Unstored != 2 {
		t.Errorf("%d are said to have no NZB", sum.Unstored)
	}
	lacks := must(w.service.UnstoredCopies(t.Context(), arrOwner, "radarr"))
	if len(lacks) != 2 || lacks[0].File != 3 || lacks[0].Download != "" || !slices.Equal(lacks[0].At, []string{"/mnt/mount/a.mkv"}) ||
		lacks[1].File != 5 || lacks[1].Download != "nzo_3" || !slices.Equal(lacks[1].At, []string{"/mnt/mount/b.mkv", "/mnt/dl/complete/B.Film/b.mkv"}) {
		t.Fatalf("%+v", lacks)
	}
	var row string
	check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT detail FROM keep_imports WHERE item=8`).Scan(&row))
	if strings.Contains(row, "nzo_2") || strings.Contains(row, `"at"`) {
		t.Errorf("what nobody asks for stays: %s", row)
	}

	note := func() (int, error) {
		return w.service.NoteStored(t.Context(), arrOwner, "radarr", []keep.StoredCopy{{Row: lacks[0].Row, File: 3, Key: key, Size: size}})
	}
	w.begin("radarr", items...) // read anew
	if _, err := note(); !errors.Is(err, keep.ErrImportMoved) {
		t.Errorf("read anew: %v", err)
	}
	lacks = must(w.service.UnstoredCopies(t.Context(), arrOwner, "radarr"))
	// What was asked for in vain is refused as well, and one that the vault has let go of stays as it is.
	nothing := []keep.StoredCopy{{Row: lacks[0].Row, File: 3}}
	of := func(dead int) {
		_, err := dbOf(w.Store).ExecContext(t.Context(), `UPDATE vault_releases SET dead=? WHERE key=?`, dead, key)
		check(t, err)
	}
	of(2)
	for _, copies := range [][]keep.StoredCopy{nothing, {{Row: lacks[0].Row, File: 3, Key: key, Size: size}}} {
		if n, err := w.service.NoteStored(t.Context(), arrOwner, "radarr", copies); n != 0 || err != nil {
			t.Errorf("%d noted, %v", n, err)
		}
	}
	if again := must(w.service.UnstoredCopies(t.Context(), arrOwner, "radarr")); len(again) != 2 || !slices.Equal(again[0].At, lacks[0].At) || again[0].Download != lacks[0].Download {
		t.Errorf("it is not asked for again: %+v", again)
	}
	of(0)
	if _, err := w.service.NoteStored(t.Context(), arrOwner, "radarr", []keep.StoredCopy{{Row: lacks[0].Row - 1000, File: 3}}); !errors.Is(err, keep.ErrImportMoved) {
		t.Errorf("of a reading before: %v", err)
	}
	if n := must(note()); n != 1 {
		t.Errorf("%d noted", n)
	}
	if sum := must(w.service.Import(t.Context(), arrOwner, "radarr", keep.ImportConfirm{})); sum.Unstored != 1 || !sum.Ready {
		t.Errorf("%+v", sum)
	}
	var held int
	check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_import_nzbs WHERE vault_key=?`, key).Scan(&held))
	if held != 2 {
		t.Errorf("%d titles hold it", held)
	}
	w.confirm("radarr", keep.ImportConfirm{})
	if got := w.of(film); got != key {
		t.Errorf("the film has %q", got)
	}
	if _, err := note(); !errors.Is(err, keep.ErrImportMoved) {
		t.Errorf("confirmed: %v", err)
	}
	if _, err := w.service.UnstoredCopies(t.Context(), arrOwner, "radarr"); !errors.Is(err, keep.ErrImportMoved) {
		t.Errorf("none any more: %v", err)
	}
	if _, err := w.service.UnstoredCopies(t.Context(), keep.Principal{ID: 9}, "radarr"); !errors.Is(err, keep.ErrForbidden) {
		t.Errorf("somebody else: %v", err)
	}
}

// Another server that makes room in the vault, as one here notes an NZB for an import, waits for that
// and then keeps it.
func TestNotedNZBStaysBesideAnotherServersPut(t *testing.T) {
	w := newPostWorld(t)
	db := dbOf(w.Store)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("whoever writes to SQLite is alone")
	}
	key := w.post("A.Film.2020-GRP", postedFile{"a.mkv", 9})
	other := must(vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: db, NodeID: "other", CapBytes: 1}))
	w.came[3] = keep.ImportCopy{Other: true}
	w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
	row := must(w.service.UnstoredCopies(t.Context(), arrOwner, "radarr"))[0].Row
	tx := must(db.BeginTx(t.Context(), nil))
	defer tx.Rollback()
	if there := must(vault.Settle(t.Context(), store.Postgres, tx, []vault.Key{vault.Key(key), "gone"})); len(there) != 1 || !there[vault.Key(key)] {
		t.Fatalf("%v", there)
	}
	must(tx.ExecContext(t.Context(), `INSERT INTO keep_import_nzbs(import_id,vault_key) VALUES(?,?)`, row, key))
	put := make(chan error, 1)
	go func() {
		_, err := other.Put(t.Context(), vault.PutRequest{NZB: []byte(`<nzb><file subject="&quot;b.mkv&quot;" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">b@b</segment></segments></file></nzb>`)})
		put <- err
	}()
	for waits := 0; waits == 0 && len(put) == 0; {
		check(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pg_locks WHERE NOT granted AND locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&waits))
	}
	check(t, tx.Commit())
	check(t, <-put)
	if _, err := w.Vault.Get(t.Context(), vault.Key(key)); err != nil {
		t.Errorf("it went: %v", err)
	}
}

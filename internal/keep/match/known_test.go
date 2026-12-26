package match

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// arrWorld is an install with nothing kept, one account and what a Sonarr or Radarr says
// it has. Whatever searches or adds fails the test.
type arrWorld struct {
	*testing.T
	Sources
	accounts []debrid.KeepInventory
	files    map[string][]debrid.KeepFile // of a torrent, wherever it is
	reads    map[string]int               // of the files of an item
	names    []debrid.KeepNames
	episodes core.EpisodeList
	loads    [][]int
	came     map[int]keep.ImportCopy
	shows    map[int][]keep.ImportEpisode
	sizes    map[int]int64                                                                // of the server's files, else their numbers
	known    func(context.Context, *core.Title, core.Release) (core.Release, bool, error) // nil for one that takes all
	barred   map[string]bool
	cut      bool             // the server's history is not read to its end
	unread   map[string]error // why nobody says a torrent's files
	// unnumbered are the torrents whose numbers cannot be told now.
	unnumbered map[string]bool
	service    keep.Service
	turn       *keep.Imports
	lists      func() error // before the catalogue says a show's episodes
	ask        func() error // before every answer the turn gets from outside its database
}

const arrOne = "one"

var (
	arrOwner = keep.Principal{ID: 1, Owner: true}
	film     = core.MovieKey(70)
	arrShow  = core.ShowKey(5)
	errDown  = errors.New("the account does not answer")
)

func hashOf(c string) string { return strings.Repeat(c, 40) }

func sized(path string, size int64) debrid.KeepFile {
	return debrid.KeepFile{Path: path, Size: size, Selected: true}
}

func newArrWorld(t *testing.T) *arrWorld {
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
	s, _ := fixture(t)
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime, nil })
	must(dbOf(s.Store).ExecContext(t.Context(), `DELETE FROM keep_titles`))
	w := &arrWorld{T: t, Sources: s, files: map[string][]debrid.KeepFile{}, reads: map[string]int{}, came: map[int]keep.ImportCopy{}, shows: map[int][]keep.ImportEpisode{}, barred: map[string]bool{}, unread: map[string]error{}, unnumbered: map[string]bool{}, ask: func() error { return nil }, lists: func() error { return nil },
		names: []debrid.KeepNames{{ProviderID: arrOne, Hashes: map[string][]string{}, Listed: map[string]string{}}}}
	w.account(arrOne, config.DebridRealDebrid)
	w.InstallID = "local"
	w.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{}, false, nil
	}
	w.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		t.Error("an add")
		return debrid.KeepReceipt{}, errors.New("no")
	}
	w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		t.Error("a search")
		return nil, nil
	}
	w.Inventories = func(context.Context) []debrid.KeepInventory { return slices.Clone(w.accounts) }
	w.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		if key.Kind() == core.KindMovie {
			return &core.Title{Key: key, Type: core.TypeMovie, Title: "A Film", Year: 2020, Released: executionTime.AddDate(-5, 0, 0)}, nil
		}
		for _, e := range w.episodes.Episodes {
			if e.Key == key {
				return &core.Title{Key: key, Type: core.TypeEpisode, ShowKey: arrShow, ShowTitle: "Signal", Season: e.Season, Episode: e.Episode, EpisodeOrder: w.episodes.Order, IDs: e.IDs, Released: e.AirDate}, nil
			}
		}
		return nil, core.ErrNotFound
	}
	w.service = keep.Service{Store: w.Store, ProfileFor: func(context.Context, int64, core.RatingKey) (string, error) { return "HD", nil }}
	w.term()
	return w
}

// account adds an account of a kind to the install.
func (w *arrWorld) account(id, kind string) *debrid.KeepInventory {
	w.accounts = append(w.accounts, debrid.KeepInventory{ProviderID: id, Kind: kind, Fingerprint: id + " user", CredentialFP: id + " cred", Items: map[string][]debrid.KeepItem{},
		Files: func(_ context.Context, hash, item string) ([]debrid.KeepFile, error) {
			w.reads[id+" "+item]++
			return w.files[hash], w.unread[hash]
		},
		State: func(_ context.Context, hash, _ string) debrid.KeepLookup {
			return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hash, State: debrid.ObservedFinished}
		}})
	return &w.accounts[len(w.accounts)-1]
}

// has puts a torrent on the first account, under a name.
func (w *arrWorld) has(hash, name string, files ...debrid.KeepFile) {
	w.accounts[0].Items[hash] = []debrid.KeepItem{{ID: "item " + hash[:4], State: debrid.ObservedFinished}}
	w.files[hash] = files
	key := debrid.KeepNameKey(name)
	w.names[0].Hashes[key], w.names[0].Listed[hash] = append(w.names[0].Hashes[key], hash), name
}

// term is a new term of the leader: nothing but the database is left of the one before.
func (w *arrWorld) term() {
	find := &Finder{Sources: w.Sources, Names: func(context.Context) []debrid.KeepNames { return w.names }, Known: func(ctx context.Context, t *core.Title, r core.Release) (core.Release, bool, error) {
		if w.known != nil {
			return w.known(ctx, t, r)
		}
		if w.barred[cmp.Or(r.InfoHash, r.ContentID)] {
			return core.Release{}, false, nil
		}
		if w.unnumbered[cmp.Or(r.InfoHash, r.ContentID)] {
			return core.Release{}, false, core.ErrSourceUnavailable
		}
		if r.Target = nil; t.Type == core.TypeEpisode && r.InfoHash != hashOf("c") {
			r.Target = &core.ReleaseTarget{Season: t.Season, Episode: t.Episode}
		}
		return r, true, nil
	}}
	w.turn = &keep.Imports{Store: w.Store, Find: func(ctx context.Context, wants []keep.ImportWant) (keep.ImportFound, error) {
		if err := w.ask(); err != nil {
			return nil, err
		}
		return find.Find(ctx, wants)
	}, Forget: find.Forget, Prepare: find.Prepare, Profile: w.service.ProfileFor,
		Resolve: func(_ context.Context, show bool, ids core.IDs) (core.RatingKey, error) {
			if err := w.ask(); err != nil {
				return 0, err
			}
			switch {
			case show && ids.TVDB == 5:
				return arrShow, nil
			case !show && ids.TMDB > 0:
				return core.MovieKey(ids.TMDB), nil
			}
			return 0, core.ErrNotFound
		},
		Read: func(_ context.Context, _ string, item int, t keep.ImportTitle) (keep.ImportTitle, error) {
			if t.Show {
				t.Episodes = w.shows[item]
				for _, e := range t.Episodes {
					if e.File != 0 && !slices.ContainsFunc(t.Copies, func(c keep.ImportCopy) bool { return c.File == e.File }) {
						t.Copies = append(t.Copies, keep.ImportCopy{File: e.File, Size: cmp.Or(w.sizes[e.File], int64(e.File))})
					}
				}
			}
			return t, w.ask()
		},
		Came: func(_ context.Context, _ string, files map[int]bool) (map[int]keep.ImportCopy, bool, error) {
			out := maps.Clone(w.came)
			maps.DeleteFunc(out, func(id int, _ keep.ImportCopy) bool { return !files[id] })
			return out, !w.cut, w.ask()
		},
		Episodes: func(context.Context, core.RatingKey) (core.EpisodeList, error) {
			return w.episodes, errors.Join(w.lists(), w.ask())
		},
		Load: func(_ context.Context, _ core.RatingKey, seasons []int) error {
			w.loads = append(w.loads, seasons)
			return nil
		}}
}

// next does pieces until there is nothing more to do now. What fails is put off, and shows
// in the summary.
func (w *arrWorld) next() {
	w.Helper()
	for range 200 {
		if did, _, err := w.turn.Next(w.Context()); !did {
			check(w.T, err)
			return
		}
	}
	w.Fatal("it does not end")
}

func (w *arrWorld) begin(source string, items ...keep.ImportItem) keep.ImportSummary {
	w.Helper()
	check(w.T, w.service.BeginImport(w.Context(), arrOwner, source, "", items))
	w.next()
	return must(w.service.Import(w.Context(), arrOwner, source, keep.ImportConfirm{}))
}

func (w *arrWorld) confirm(source string, c keep.ImportConfirm) {
	w.Helper()
	check(w.T, w.service.ConfirmImport(w.Context(), arrOwner, source, c))
	w.next()
}

// left is how many titles of source are still to do.
func (w *arrWorld) left(source string) int {
	sum, err := w.service.Import(w.Context(), arrOwner, source, keep.ImportConfirm{})
	if errors.Is(err, keep.ErrNotFound) {
		return 0
	}
	check(w.T, err)
	return sum.Titles
}

// of is the hash a title is bound to, "" for none, "missing" with a job and "not kept"
// without a keep.
func (w *arrWorld) of(key core.RatingKey) string {
	w.Helper()
	k, err := w.Store.Find(w.Context(), key, keep.ScopeTitle, keep.AutoSlot)
	if errors.Is(err, keep.ErrNotFound) {
		return "not kept"
	}
	check(w.T, err)
	b := must(w.Store.Bindings(w.Context(), k.ID))[0]
	jobs := must(w.Store.Jobs(w.Context(), k.ID))
	switch {
	case b.HoldID != 0 && len(jobs) > 0:
		w.Errorf("%d is bound and has a job", key)
		fallthrough
	case b.HoldID != 0:
		return must(w.Store.Hold(w.Context(), b.HoldID)).ContentKey
	case len(jobs) > 0:
		return "missing"
	}
	return ""
}

func arrFilm(item int, tmdb int64, wanted bool, copies ...keep.ImportCopy) keep.ImportItem {
	return keep.ImportItem{Item: item, ArrProfile: 4, ImportTitle: keep.ImportTitle{Name: "A Film", Year: 2020, IDs: core.IDs{TMDB: tmdb}, Wanted: wanted, Copies: copies}}
}

// The three ways to a file, each with a torrent that has it, one with another size, two
// that have it, and none. The torrent's own files decide every time; nothing is searched
// and nothing added.
func TestImportFindsTheCopy(t *testing.T) {
	a, b := hashOf("a"), hashOf("b")
	const name, size = "A.Film.2020-GRP", int64(5 << 30)
	ways := map[string]keep.ImportCopy{
		"hash":        {Hash: a},
		"path":        {From: []string{"/downloads/films/" + name + "/sub/a.film.mkv"}},
		"single file": {From: []string{"/mnt/all/" + name + ".mkv"}},
		"windows":     {From: []string{`D:\downloads\` + name + `\a.film.mkv`}},
		"name":        {Name: name},
	}
	for way, c := range ways {
		for _, tc := range []struct {
			name  string
			setup func(w *arrWorld)
			want  string
		}{
			{"there", func(w *arrWorld) { w.has(a, name, sized("a.film.mkv", size)) }, a},
			{"there with other files", func(w *arrWorld) {
				w.has(a, name, sized("a.film.mkv", size), sized("a.film.sample.mkv", 1<<20), sized("a.film.nfo", 10))
			}, a},
			{"another size", func(w *arrWorld) { w.has(a, name, sized("a.film.mkv", size-1)) }, map[bool]string{true: a, false: "missing"}[way == "hash"]},
			{"not selected", func(w *arrWorld) { w.has(a, name, debrid.KeepFile{Path: "a.film.mkv", Size: size}) }, "missing"},
			{"two", func(w *arrWorld) {
				w.has(a, name, sized("a.film.mkv", size))
				w.has(b, name, sized("a.film.mkv", size))
			}, map[bool]string{true: a, false: "missing"}[way == "hash"]},
			{"two of one name, one with that size", func(w *arrWorld) {
				w.has(b, name, sized("a.film.mkv", size+1))
				w.has(a, name, sized("a.film.mkv", size))
			}, a},
			{"none", func(*arrWorld) {}, "missing"},
			{"failed there", func(w *arrWorld) {
				w.has(a, name, sized("a.film.mkv", size))
				w.accounts[0].Items[a] = nil
			}, "missing"},
			{"blocked", func(w *arrWorld) {
				w.has(a, name, sized("a.film.mkv", size))
				w.barred[a] = true
			}, "missing"},
		} {
			t.Run(way+"/"+tc.name, func(t *testing.T) {
				w := newArrWorld(t)
				tc.setup(w)
				w.came[3] = c
				sum := w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: size}))
				if !sum.Ready || sum.Films != 1 || sum.Files != 1 || sum.Disk != 0 || w.of(film) != "not kept" {
					t.Fatalf("summary %+v, %s", sum, w.of(film))
				}
				w.confirm("radarr", keep.ImportConfirm{})
				if got := w.of(film); got != tc.want || w.left("radarr") != 0 {
					t.Errorf("got %s, %d left", got, w.left("radarr"))
				}
				if tc.want == a {
					var origin string
					check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT origin FROM keep_routes`).Scan(&origin))
					if origin != "matched" {
						t.Errorf("the item is %s", origin)
					}
				}
			})
		}
	}
}

// What a found copy is called decides what it is compared by for good: the server's name
// for the release if that says a quality and is of as many episodes, else that of the
// torrent, and of two the one that says a quality. A pack never gets the name of one of its
// episodes, and none is called by its hash that has any other name.
func TestImportNamesTheCopy(t *testing.T) {
	a := hashOf("a")
	const (
		film1, film0 = "A.Film.2020.2160p.WEB-DL.DV.H265-GRP", "A.Film.2020"
		one1, one0   = "Signal.S01E01.1080p.WEB-DL.H264-GRP", "Signal.S01E01"
		pack1, pack0 = "Signal.S01.1080p.BluRay.x264-GRP", "Signal.S01"
	)
	single, pack := signalPack(1)[:1], signalPack(1)
	inFolder := func(folder string, files []debrid.KeepFile) (out []debrid.KeepFile) {
		for _, f := range files {
			out = append(out, sized(folder+"/"+f.Path, f.Size))
		}
		return out
	}
	picture := []debrid.KeepFile{sized("a.film.mkv", 11)}
	for _, tc := range []struct {
		name, server, account string
		files                 []debrid.KeepFile
		want                  string
	}{
		{"film, both good", film1, "A.Film.2020.2160p.WEB-DL.H265", picture, film1},
		{"film, the account's says nothing", film1, film0, picture, film1},
		{"film, the server's says nothing", film0, film1, picture, film1},
		{"film, neither says anything", "A Film", film0, picture, film0},
		{"film, no server's", "", film1, picture, film1},
		{"film, no account's", film1, "", picture, film1},
		{"film, a height alone is no quality", "A.Film.2020.1080p", film1, picture, film1},
		{"film, only a folder", "", "", inFolder(film1, picture), film1},
		{"film, only a file", "", "", []debrid.KeepFile{sized(film1+".mkv", 11)}, film1},
		{"film, a file says more than its folder", "", "", []debrid.KeepFile{sized("A Film/"+film1+".mkv", 11), sized("A Film/a.nfo", 1)}, film1},
		{"episode, both good", one1, "Signal.S01E01.1080p.WEB-DL.H264-OTHER", single, one1},
		{"episode, the account's says nothing", one1, one0, single, one1},
		{"episode, the account's has no number", one1, "Signal", single, one1},
		{"episode, the server's says nothing", one0, one1, single, one1},
		{"episode, the server's is a pack's", pack1, one1, single, one1},
		{"episode, no account's", one1, "", single, one1},
		{"episode, no name at all", "", "", single, one0},
		{"pack, both good", pack1, "Signal.S01.1080p.BluRay.x264-OTHER", pack, pack1},
		{"pack, the account's says nothing", pack1, pack0, pack, pack1},
		{"pack, the server's says nothing", pack0, pack1, pack, pack1},
		{"pack, the server's is an episode's", one1, pack1, pack, pack1},
		{"pack, the server's is an episode's, the account's says nothing", one1, pack0, pack, pack0},
		{"pack, the server's is an episode's, the account's has no number", one1, "Signal", pack, "Signal"},
		{"pack, the server's is an episode's, no account's", one1, "", inFolder(pack1, pack), pack1},
		{"pack, nothing but its episodes' names", one1, "", pack, a},
		{"pack, no account's", pack1, "", pack, pack1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			w.signal(1)
			w.has(a, cmp.Or(tc.account, "x"), tc.files...)
			if tc.account == "" {
				w.names[0].Listed, w.names[0].Hashes = nil, nil
			}
			w.came[11] = keep.ImportCopy{Hash: a, Name: tc.server}
			key, item := film, arrFilm(7, 70, true, keep.ImportCopy{File: 11, Size: 11})
			if strings.HasPrefix(tc.name, "episode") || strings.HasPrefix(tc.name, "pack") {
				key, item = core.EpisodeKey(5, 1, 1), signalItem(true, keep.Policy{All: true})
				w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11)}
			}
			w.begin("arr", item)
			w.confirm("arr", keep.ImportConfirm{})
			if got := w.of(key); got != a {
				t.Fatal(got)
			}
			c := must(w.Store.BoundCopy(t.Context(), must(w.Store.Find(t.Context(), key, keep.ScopeTitle, keep.AutoSlot)).ID, key))
			stored := must(w.Vault.Entry(t.Context(), vault.TorrentKey(a)))
			if c.Name != tc.want || c.Hold.Name != tc.want || stored.Name != tc.want || c.File != tc.files[0].Path {
				t.Errorf("called %q, %q and %q, with %s; want %q", c.Name, c.Hold.Name, stored.Name, c.File, tc.want)
			}
		})
	}
}

// What Keep or the library has already keeps the name it has there.
func TestImportLeavesTheNameItHas(t *testing.T) {
	const had = "A.Film.2020.2160p.WEB-DL.DV.H265-GRP"
	for _, of := range []string{"a hold", "a hold without one", "the library"} {
		t.Run(of, func(t *testing.T) {
			w := newArrWorld(t)
			a := hashOf("a")
			w.has(a, "A.Film.2020.1080p.WEB-DL.H264-ACC", sized("a.film.mkv", 11))
			want, stored := had, had
			switch of {
			case "the library":
				r := core.Release{ID: "r", Protocol: core.ProtocolTorrent, InfoHash: a, Name: had}
				must(w.Vault.Put(t.Context(), vault.TorrentRecord(r, []vault.TorrentFile{{Path: "a.film.mkv", Size: 11}}, nil)))
			case "a hold":
				must(w.Store.PutHold(t.Context(), keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: a, Name: had}))
				stored = "A.Film.2020.1080p.WEB-DL.H264-SRV"
			default:
				must(w.Store.PutHold(t.Context(), keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: a}))
				want, stored = "A.Film.2020.1080p.WEB-DL.H264-SRV", "A.Film.2020.1080p.WEB-DL.H264-SRV"
			}
			w.came[11] = keep.ImportCopy{Hash: a, Name: "A.Film.2020.1080p.WEB-DL.H264-SRV"}
			w.begin("arr", arrFilm(7, 70, true, keep.ImportCopy{File: 11, Size: 11}))
			w.confirm("arr", keep.ImportConfirm{})
			if got := w.of(film); got != a {
				t.Fatal(got)
			}
			c := must(w.Store.BoundCopy(t.Context(), must(w.Store.Find(t.Context(), film, keep.ScopeTitle, keep.AutoSlot)).ID, film))
			if e := must(w.Vault.Entry(t.Context(), vault.TorrentKey(a))); c.Name != want || c.Hold.Name != want || e.Name != stored {
				t.Errorf("called %q and %q, stored %q; want %q and %q", c.Name, c.Hold.Name, e.Name, want, stored)
			}
		})
	}
}

// A hash that is not there does not end it: the same file can be there in another torrent.
func TestImportGoesOnToTheNextWay(t *testing.T) {
	w := newArrWorld(t)
	w.has(hashOf("b"), "A.Film.2020-GRP", sized("a.film.mkv", 9))
	w.came[3] = keep.ImportCopy{Hash: hashOf("a"), Name: "A.Film.2020-GRP"}
	w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
	w.confirm("radarr", keep.ImportConfirm{})
	if got := w.of(film); got != hashOf("b") {
		t.Error(got)
	}
}

// What an account that does not say what it has means for a title, and that it is so for
// every kind that has a list.
func TestImportWaitsForAccounts(t *testing.T) {
	const name = "A.Film.2020-GRP"
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridDebridLink, config.DebridOffcloud, config.DebridTorrin} {
		for _, tc := range []struct {
			name  string
			setup func(w *arrWorld)
			want  string
			waits bool
		}{
			{"found", func(w *arrWorld) { w.has(hashOf("a"), name, sized("a.mkv", 9)) }, hashOf("a"), false},
			{"not on it", func(*arrWorld) {}, "missing", false},
			{"unreadable", func(w *arrWorld) { w.accounts[0].Err = errDown }, "not kept", true},
			{"nobody else waits for it any more", func(w *arrWorld) {
				w.accounts[0].Err, w.accounts[0].Left = errDown, true
				w.account("two", config.DebridRealDebrid)
			}, "not kept", true},
			{"unreadable, and it takes no adds", func(w *arrWorld) {
				w.accounts[0].Err, w.accounts[0].NoAdds = errDown, true
				w.account("two", config.DebridRealDebrid)
			}, "not kept", true},
			{"its names unreadable, and it takes no adds", func(w *arrWorld) {
				w.names[0].Err, w.accounts[0].NoAdds, w.accounts[0].Left = errDown, true, true
				w.account("two", config.DebridRealDebrid)
			}, "not kept", true},
			{"not set up", func(w *arrWorld) {
				w.accounts[0] = debrid.KeepInventory{ProviderID: arrOne, Err: errDown}
				w.account("two", config.DebridRealDebrid)
			}, "not kept", true},
			{"in an unknown state", func(w *arrWorld) { w.accounts[0].Uncertain = map[string]bool{hashOf("a"): true} }, "not kept", true},
			{"unreadable, and another has it", func(w *arrWorld) {
				w.has(hashOf("a"), name, sized("a.mkv", 9))
				other := w.account("two", config.DebridRealDebrid)
				other.Err = errDown
			}, hashOf("a"), false},
			{"its names unreadable", func(w *arrWorld) { w.names[0].Err = errDown }, "not kept", true},
			{"its files unreadable", func(w *arrWorld) {
				w.has(hashOf("a"), name)
				w.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, errDown }
			}, "not kept", true},
			{"its files not listed yet", func(w *arrWorld) {
				w.has(hashOf("a"), name)
				w.unread[hashOf("a")] = debrid.ErrFilesIncomplete
			}, "not kept", true},
			{"still downloading", func(w *arrWorld) {
				w.has(hashOf("a"), name, sized("a.mkv", 9))
				w.accounts[0].Items[hashOf("a")][0].State = debrid.ObservedTransfer
				w.accounts[0].State = func(context.Context, string, string) debrid.KeepLookup {
					return debrid.KeepLookup{Answer: debrid.KeepPresent, Hash: hashOf("a"), State: debrid.ObservedTransfer}
				}
			}, "missing", false},
			{"beside a service without items that is down", func(w *arrWorld) {
				w.accounts[0].Items[hashOf("b")] = nil // it can be read, and does not have it
				other := w.account("two", config.DebridPremiumize)
				other.Err, other.Cached = errDown, func(context.Context, []string) (map[string]bool, error) {
					w.Error("it is asked")
					return nil, errDown
				}
			}, "missing", false},
		} {
			if kind != config.DebridRealDebrid && !slices.Contains([]string{"found", "not on it", "unreadable"}, tc.name) {
				continue // the kind says nothing there
			}
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				w := newArrWorld(t)
				w.accounts[0].Kind = kind
				w.came[3] = keep.ImportCopy{Hash: hashOf("a"), Name: name}
				w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
				tc.setup(w)
				w.confirm("radarr", keep.ImportConfirm{})
				sum, _ := w.service.Import(t.Context(), arrOwner, "radarr", keep.ImportConfirm{})
				// What the account says of one item is not the account.
				unread := tc.waits && !strings.HasPrefix(tc.name, "in an") && !strings.HasPrefix(tc.name, "its files")
				if got := w.of(film); got != tc.want || (sum.Waits == 1) != tc.waits || unread != slices.Equal(sum.WaitsFor, []string{arrOne}) {
					t.Errorf("got %s, waits %+v", got, sum)
				}
				// One that is not wanted is not let go of either while nobody can tell.
				w.begin("others", arrFilm(8, 71, false, keep.ImportCopy{File: 3, Size: 9}))
				w.confirm("others", keep.ImportConfirm{})
				if (w.left("others") == 1) != tc.waits {
					t.Errorf("%d left that are not wanted", w.left("others"))
				}
			})
		}
	}
}

// Who gets what, by whether it is wanted there and what is known of its file.
func TestImportWhatIsWanted(t *testing.T) {
	known := keep.ImportCopy{Hash: hashOf("a")}
	for _, tc := range []struct {
		name    string
		wanted  bool
		file    bool
		came    *keep.ImportCopy
		there   bool
		disk    bool
		want    string
		summary [4]int // films, files, disk, unwanted
	}{
		{"wanted, no file", true, false, nil, false, false, "missing", [4]int{1, 0, 0, 0}},
		{"wanted, there", true, true, &known, true, false, hashOf("a"), [4]int{1, 1, 0, 0}},
		{"wanted, by a torrent client that names none", true, true, &keep.ImportCopy{Name: "A.Film-GRP"}, false, false, "missing", [4]int{1, 1, 0, 0}},
		{"wanted, from Usenet", true, true, &keep.ImportCopy{Other: true}, false, false, "not kept", [4]int{}},
		{"wanted, only on a disk", true, true, nil, false, false, "not kept", [4]int{1, 0, 1, 0}},
		{"wanted, only on a disk, asked for", true, true, nil, false, true, "missing", [4]int{1, 0, 1, 0}},
		{"not wanted, there", false, true, &known, true, false, hashOf("a"), [4]int{0, 0, 0, 1}},
		{"not wanted, not there", false, true, &known, false, false, "not kept", [4]int{0, 0, 0, 1}},
		{"not wanted, only on a disk", false, true, nil, false, true, "not kept", [4]int{0, 0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			item := arrFilm(7, 70, tc.wanted)
			if tc.file {
				item.Copies = []keep.ImportCopy{{File: 3, Size: 9}}
			}
			if tc.came != nil {
				w.came[3] = *tc.came
			}
			if tc.there {
				w.has(hashOf("a"), "x", sized("a.mkv", 9))
			}
			sum := w.begin("radarr", item)
			if got := [4]int{sum.Films, sum.Files, sum.Disk, sum.Unwanted}; got != tc.summary {
				t.Errorf("summary %+v", sum)
			}
			w.confirm("radarr", keep.ImportConfirm{Disk: tc.disk})
			if got := w.of(film); got != tc.want || w.left("radarr") != 0 {
				t.Errorf("got %s, %d left", got, w.left("radarr"))
			}
		})
	}
}

// signal is a show of n seasons with three episodes each, all out, and specials.
func (w *arrWorld) signal(seasons int) {
	w.episodes = core.EpisodeList{Show: arrShow, Title: "Signal", Listed: true}
	for s := 0; s <= seasons; s++ {
		w.episodes.Seasons = append(w.episodes.Seasons, core.ListedSeason{Season: s, Count: 3, Whole: true})
		for e := 1; e <= 3; e++ {
			w.episodes.Episodes = append(w.episodes.Episodes, core.ListedEpisode{Key: core.EpisodeKey(5, s, e), IDs: core.IDs{TVDB: int64(1000 + 10*s + e)}, Season: s, Episode: e, AirDate: executionTime.AddDate(-1, s, e)})
		}
	}
}

func arrEpisode(s, e int, wanted bool, file int) keep.ImportEpisode {
	return keep.ImportEpisode{TVDB: int64(1000 + 10*s + e), Season: s, Episode: e, Wanted: wanted, File: file}
}

func signalPack(s int) (files []debrid.KeepFile) {
	for e := 1; e <= 3; e++ {
		files = append(files, sized(fmt.Sprintf("Signal.S%02dE%02d.mkv", s, e), int64(10*s+e)))
	}
	return files
}

func signalItem(wanted bool, p keep.Policy) keep.ImportItem {
	return keep.ImportItem{Item: 4, ImportTitle: keep.ImportTitle{Name: "Signal", Show: true, Folder: "/shows/Signal", IDs: core.IDs{TVDB: 5}, Wanted: wanted, Shows: p}}
}

// A show comes with its flags, and each episode gets its own file of the pack, which is
// read once. Nothing is searched.
func TestImportShow(t *testing.T) {
	w := newArrWorld(t)
	w.signal(3)
	w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
	w.shows[4] = []keep.ImportEpisode{
		arrEpisode(0, 1, true, 0),                                                          // the one special that is wanted
		arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 13), // all there
		arrEpisode(2, 1, false, 0), arrEpisode(2, 2, true, 0), arrEpisode(2, 3, true, 23), // one off, one missing, one only on a disk
		arrEpisode(3, 1, false, 31), arrEpisode(3, 2, false, 32), arrEpisode(3, 3, false, 0), // not wanted, the first two have a file and one of them is there
		{TVDB: 9, Season: 1, Episode: 9, Wanted: true},
	}
	for _, id := range []int{11, 12, 13} {
		w.came[id] = keep.ImportCopy{Hash: hashOf("a")}
	}
	w.came[31], w.came[32] = keep.ImportCopy{Hash: hashOf("c")}, keep.ImportCopy{Hash: hashOf("d")}
	w.has(hashOf("c"), "Signal.S03E01", signalPack(3)[0])
	sum := w.begin("sonarr", signalItem(true, keep.Policy{Seasons: []int{1, 2}}))
	if sum.Shows != 1 || sum.Episodes != 6 || sum.Files != 3 || sum.Disk != 1 || sum.Unwanted != 2 || len(sum.Unknown) != 1 || !slices.Equal(sum.Unknown[0].Episodes, []string{"S01E09"}) {
		t.Fatalf("summary %+v", sum)
	}
	w.confirm("sonarr", keep.ImportConfirm{Profiles: map[int]string{0: "Best"}})
	want := map[core.RatingKey]string{
		core.EpisodeKey(5, 0, 1): "", core.EpisodeKey(5, 0, 2): "not kept",
		core.EpisodeKey(5, 1, 1): hashOf("a"), core.EpisodeKey(5, 1, 2): hashOf("a"), core.EpisodeKey(5, 1, 3): hashOf("a"),
		core.EpisodeKey(5, 2, 1): "not kept", core.EpisodeKey(5, 2, 2): "", core.EpisodeKey(5, 2, 3): "not kept",
		core.EpisodeKey(5, 3, 1): hashOf("c"), core.EpisodeKey(5, 3, 2): "not kept", core.EpisodeKey(5, 3, 3): "not kept",
	}
	for key, want := range want {
		if got := w.of(key); got != want {
			t.Errorf("%d: %s, want %s", key, got, want)
		}
	}
	if w.left("sonarr") != 0 || w.reads["one item aaaa"] != 1 {
		t.Errorf("%d left, %v read", w.left("sonarr"), w.reads)
	}
	if k := must(w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot)); k.Profile != "Best" {
		t.Errorf("profile %s", k.Profile)
	}
	for ep := 1; ep <= 3; ep++ {
		if b := must(w.Store.Bindings(t.Context(), must(w.Store.Find(t.Context(), core.EpisodeKey(5, 1, ep), keep.ScopeTitle, keep.AutoSlot)).ID))[0]; b.FilePath != fmt.Sprintf("Signal.S01E%02d.mkv", ep) {
			t.Errorf("episode %d has %s", ep, b.FilePath)
		}
	}
}

// What is not monitored there is left alone here: it keeps exactly the copy that it came
// with, as if a person had picked that. Whatever is monitored gets a better one, from the
// feeds and from a pack, also beside it in the same torrent.
func TestImportLeavesAloneWhatIsNotMonitored(t *testing.T) {
	for _, monitored := range []bool{true, false} {
		t.Run(fmt.Sprintf("the show is monitored %v", monitored), func(t *testing.T) {
			w := newArrWorld(t)
			ctx := t.Context()
			w.signal(2)
			a, b, c, d := hashOf("a"), hashOf("b"), hashOf("e"), hashOf("d")
			w.has(a, "A.Film.2020.1080p.WEB-DL.H264-GRP", sized("a.film.mkv", 3))
			w.has(b, "A.Film.2020.1080p.WEB-DL.H264-TWO", sized("a.film.mkv", 4))
			w.has(c, "Signal.S01.1080p.WEB-DL.H264-GRP", signalPack(1)...)
			w.has(d, "Signal.S01-S02.2160p.WEB-DL.H265-GRP", append(signalPack(1), signalPack(2)[0])...)
			w.came[3], w.came[4], w.came[21] = keep.ImportCopy{Hash: a}, keep.ImportCopy{Hash: b}, keep.ImportCopy{Hash: d}
			for _, id := range []int{11, 12, 13} {
				w.came[id] = keep.ImportCopy{Hash: c}
			}
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, false, 12), arrEpisode(1, 3, true, 13), arrEpisode(2, 1, true, 21)}
			w.begin("both", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 3}), arrFilm(8, 71, false, keep.ImportCopy{File: 4, Size: 4}), signalItem(monitored, keep.Policy{All: true, Future: true}))
			w.confirm("both", keep.ImportConfirm{})
			alone := map[core.RatingKey]bool{film: false, core.MovieKey(71): true, core.EpisodeKey(5, 1, 1): !monitored, core.EpisodeKey(5, 1, 2): true, core.EpisodeKey(5, 1, 3): !monitored, core.EpisodeKey(5, 2, 1): !monitored}
			ids, first := map[core.RatingKey]int64{}, map[core.RatingKey]string{}
			for key, alone := range alone {
				ids[key], first[key] = must(w.Store.Find(ctx, key, keep.ScopeTitle, keep.AutoSlot)).ID, w.of(key)
				if by := must(w.Store.Bindings(ctx, ids[key]))[0].BoundBy; by == "" || (by == keep.BoundByPick) != alone {
					t.Errorf("%d is bound by %q", key, by)
				}
			}
			for _, h := range must(w.Store.HeldCopies(ctx, slices.Collect(maps.Values(ids)))) { // what a feed can bring something better for
				if alone[h.TitleKey] {
					t.Errorf("%d may be replaced", h.TitleKey)
				}
				delete(ids, h.TitleKey)
			}
			for key := range ids {
				if !alone[key] {
					t.Errorf("%d may not be replaced", key)
				}
			}
			w.Store.IndexList(func() keep.ListAccounts {
				return keep.ListAccounts{Configured: map[string]string{arrOne: arrOne + " cred"}}
			})
			check(t, w.Store.RememberAccount(ctx, arrOne, arrOne+" cred", arrOne+" user", func() bool { return true }))
			w.RankHeld = func(_ context.Context, title *core.Title, _ core.KeepAsker, held []core.Release) ([]core.Release, error) {
				held[0].Target = &core.ReleaseTarget{Season: title.Season, Episode: title.Episode}
				return held, nil
			}
			w.Episodes = func(context.Context, core.RatingKey) (keys []core.RatingKey, _ error) {
				for _, e := range w.episodes.Episodes {
					keys = append(keys, e.Key)
				}
				return keys, nil
			}
			w.Better = func(_ *core.Title, _ string, held, c core.KeepCopy) (core.KeepComparison, error) {
				return core.KeepComparison{Better: strings.Contains(c.Name, "2160p") && !strings.Contains(held.Name, "2160p"), Why: core.KeepWhyQuality}, nil
			}
			var season []int64
			for ep := 1; ep <= 3; ep++ {
				season = append(season, must(w.Store.Find(ctx, core.EpisodeKey(5, 1, ep), keep.ScopeTitle, keep.AutoSlot)).ID)
			}
			_, err := w.BetterEpisodes(ctx, must(w.Store.Find(ctx, arrShow, keep.ScopeShow, keep.AutoSlot)).ID, d, season)
			check(t, err)
			for key, alone := range alone {
				want := first[key]
				if key.Kind() == core.KindEpisode && !alone {
					want = d
				}
				if got := w.of(key); got != want {
					t.Errorf("%d has %s then, want %s", key, got, want)
				}
			}
		})
	}
}

// Work of its own does not keep what is there waiting: a show of which something is found is
// kept and bound at once, whatever else is to be done and whether any account takes adds.
// Only one of which nothing is there waits.
func TestImportBindsWhatIsThereWithoutRoom(t *testing.T) {
	for _, tc := range []struct {
		name string
		full func(w *arrWorld)
	}{
		{"jobs wait for room", func(w *arrWorld) {
			for n := range 5 {
				k := must(w.Store.Add(w.Context(), keep.Keep{TitleKey: core.MovieKey(int64(900 + n)), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "2"}))
				must(w.Store.AddJob(w.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd, RetryAt: executionTime}))
			}
		}},
		{"nothing takes adds", func(w *arrWorld) { w.turn.AddsOn = func() bool { return false } }},
	} {
		for _, there := range []int{99, 0} {
			t.Run(fmt.Sprintf("%s, %d there", tc.name, there), func(t *testing.T) {
				w := newArrWorld(t)
				w.episodes = core.EpisodeList{Show: arrShow, Title: "Signal", Listed: true, Seasons: []core.ListedSeason{{Season: 1, Count: 100, Whole: true}}}
				var files []debrid.KeepFile
				for e := 1; e <= 100; e++ {
					w.episodes.Episodes = append(w.episodes.Episodes, core.ListedEpisode{Key: core.EpisodeKey(5, 1, e), IDs: core.IDs{TVDB: int64(1010 + e)}, Season: 1, Episode: e, AirDate: executionTime.AddDate(-1, 0, e)})
					file := 1000 + e
					w.came[file] = keep.ImportCopy{Hash: hashOf("a")}
					w.shows[4] = append(w.shows[4], arrEpisode(1, e, true, file))
					if e <= there {
						files = append(files, sized(fmt.Sprintf("Signal.S01E%02d.mkv", e), int64(file)))
					}
				}
				if there > 0 {
					w.has(hashOf("a"), "Signal.S01.1080p.WEB-DL.H264-GRP", files...)
				}
				tc.full(w)
				w.begin("sonarr", signalItem(true, keep.Policy{All: true}))
				w.confirm("sonarr", keep.ImportConfirm{})
				if there == 0 {
					if w.of(core.EpisodeKey(5, 1, 1)) != "not kept" || w.left("sonarr") != 1 {
						t.Errorf("%s, %d left", w.of(core.EpisodeKey(5, 1, 1)), w.left("sonarr"))
					}
					return
				}
				bound := 0
				for e := 1; e <= 100; e++ {
					if w.of(core.EpisodeKey(5, 1, e)) == hashOf("a") {
						bound++
					}
				}
				if bound != there || w.of(core.EpisodeKey(5, 1, 100)) != "" || w.left("sonarr") != 0 {
					t.Errorf("%d bound, the last %q, %d left", bound, w.of(core.EpisodeKey(5, 1, 100)), w.left("sonarr"))
				}
			})
		}
	}
}

// A show that the catalogue has not loaded is loaded while it is read, and one that it
// knows nothing of has no episode that anybody recognizes.
func TestImportShowNotLoaded(t *testing.T) {
	for _, loads := range []bool{true, false} {
		w := newArrWorld(t)
		w.signal(1)
		w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 0)}
		w.lists = func() error {
			if loads && len(w.loads) > 0 {
				return nil
			}
			return core.ErrNotFound
		}
		list := w.turn.Episodes
		w.turn.Episodes = func(ctx context.Context, show core.RatingKey) (core.EpisodeList, error) {
			l, err := list(ctx, show)
			if err != nil {
				l = core.EpisodeList{}
			}
			return l, err
		}
		sum := w.begin("sonarr", signalItem(true, keep.Policy{All: true}))
		if want := map[bool]int{true: 1}[loads]; !sum.Ready || sum.Shows != 1 || sum.Episodes != want || len(sum.Unknown) != 1-want || fmt.Sprint(w.loads) != "[[1]]" {
			t.Errorf("loads %t: %+v, asked for %v", loads, sum, w.loads)
		}
	}
}

// A show that is not wanted is kept for what is found of it and nothing else, or not at
// all.
func TestImportShowNotWanted(t *testing.T) {
	for _, there := range []bool{true, false} {
		w := newArrWorld(t)
		w.signal(1)
		w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, false, 11), arrEpisode(1, 2, false, 12), arrEpisode(1, 3, false, 0)}
		w.came[11], w.came[12] = keep.ImportCopy{Hash: hashOf("a")}, keep.ImportCopy{Hash: hashOf("b")}
		if there {
			w.has(hashOf("a"), "Signal.S01E01", signalPack(1)[0])
		}
		w.begin("sonarr", signalItem(false, keep.Policy{All: true, Future: true}))
		w.confirm("sonarr", keep.ImportConfirm{})
		k, err := w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot)
		if there != (err == nil) || w.left("sonarr") != 0 {
			t.Fatalf("there %t: kept %v, %d left", there, err, w.left("sonarr"))
		}
		if !there {
			continue
		}
		var p keep.ShowPolicy
		check(t, p.UnmarshalJSON(k.Monitor))
		if p.All || p.Future || p.Specials || len(p.Seasons) != 0 || w.of(core.EpisodeKey(5, 1, 1)) != hashOf("a") || w.of(core.EpisodeKey(5, 1, 2)) != "not kept" {
			t.Errorf("policy %+v, %s, %s", p, w.of(core.EpisodeKey(5, 1, 1)), w.of(core.EpisodeKey(5, 1, 2)))
		}
	}
}

// Episodes nobody can tell. As long as there is one, what is out here and has no
// counterpart there does not come by the show's policy: it may be that one. What is still
// to come does, and so does all of it once every episode there is recognized.
func TestImportShowNotAllRecognized(t *testing.T) {
	day := func(n int) time.Time { return executionTime.AddDate(-1, 1, n) }
	keys := []core.RatingKey{core.EpisodeKey(5, 1, 1), core.EpisodeKey(5, 1, 2), core.EpisodeKey(5, 1, 3), core.EpisodeKey(5, 1, 4)}
	a, off, open := hashOf("a"), "not kept", "" // open: kept, and it is to be searched for
	for _, tc := range []struct {
		name  string
		aired int  // the second one's day there; here it is 2, and has no id
		third int  // the third one's day here
		disk  bool // the files are only on a disk
		lacks bool // the server does not have the third
		want  []string
		names []string
	}{
		{"the same day", 2, 3, false, false, []string{a, a, a, open}, nil},
		{"a day off, and nothing on that day", 3, 9, false, false, []string{a, a, a, open}, nil},
		{"a day off, where another is", 3, 3, false, false, []string{a, off, a, open}, []string{"S01E02"}},
		{"two days off", 0, 3, false, false, []string{a, off, a, open}, []string{"S01E02"}},
		{"two days off, only on a disk", 0, 3, true, false, []string{off, off, off, open}, []string{"S01E02"}},
		{"two days off, and the server lacks the third", 0, 3, false, true, []string{a, off, off, open}, []string{"S01E02"}},
		{"the same day, and the server lacks the third", 2, 3, false, true, []string{a, a, open, open}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			w.signal(1)
			list := w.episodes.Episodes
			list[4].IDs, list[5].AirDate = core.IDs{}, day(tc.third)
			w.episodes.Episodes = append(list, core.ListedEpisode{Key: keys[3], IDs: core.IDs{TVDB: 1014}, Season: 1, Episode: 4, AirDate: executionTime.AddDate(0, 1, 0)})
			w.has(a, "Signal.S01-GRP", signalPack(1)...)
			two := arrEpisode(1, 2, true, 12)
			two.Aired = day(tc.aired).Format(time.DateOnly)
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), two}
			if !tc.lacks {
				w.shows[4] = append(w.shows[4], arrEpisode(1, 3, true, 13))
			}
			for file := 11; file <= 13 && !tc.disk; file++ {
				w.came[file] = keep.ImportCopy{Hash: a}
			}
			sum := w.begin("sonarr", signalItem(true, keep.Policy{All: true, Future: true}))
			recognized := len(w.shows[4]) - len(tc.names)
			var names []string
			for _, u := range sum.Unknown {
				names = append(names, u.Episodes...)
			}
			if !slices.Equal(names, tc.names) || sum.Episodes != recognized || sum.Files+sum.Disk != recognized {
				t.Errorf("summary %+v", sum)
			}
			w.confirm("sonarr", keep.ImportConfirm{})
			// The one to come, once it is out.
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.AddDate(0, 2, 0), nil })
			show := must(w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot))
			if _, done, err := w.Store.ReconcileShow(t.Context(), show.ID, w.turn.Episodes, 100); !done || err != nil {
				t.Fatal(done, err)
			}
			for i, want := range tc.want {
				if got := w.of(keys[i]); got != want {
					t.Errorf("episode %d: %q, want %q", i+1, got, want)
				}
			}
		})
	}
}

// Only the server's own file is bound where the torrent has one of its very size, also when
// the hash leads to it: numbers can be another episode's there. Without such a file the
// number decides, as the server can have changed its file.
func TestImportTakesTheServersFile(t *testing.T) {
	a := hashOf("a")
	for _, tc := range []struct {
		name  string
		files [3]int // of the first three episodes there, and their sizes
		swap  bool   // the first two have each other's number there
		want  [3]string
	}{
		{"as here", [3]int{11, 12, 13}, false, [3]string{a, a, a}},
		{"two swapped", [3]int{11, 12, 13}, true, [3]string{"", "", a}},
		{"files that were changed since", [3]int{91, 92, 93}, false, [3]string{a, a, a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			w.signal(1)
			w.has(a, "Signal.S01-GRP", signalPack(1)...)
			for i, file := range tc.files {
				w.shows[4], w.came[file] = append(w.shows[4], arrEpisode(1, i+1, true, file)), keep.ImportCopy{Hash: a}
			}
			if there := w.shows[4]; tc.swap {
				there[0].TVDB, there[1].TVDB = there[1].TVDB, there[0].TVDB
			}
			w.begin("sonarr", signalItem(true, keep.Policy{All: true, Future: true}))
			w.confirm("sonarr", keep.ImportConfirm{})
			if got := [3]string{w.of(core.EpisodeKey(5, 1, 1)), w.of(core.EpisodeKey(5, 1, 2)), w.of(core.EpisodeKey(5, 1, 3))}; got != tc.want || w.left("sonarr") != 0 {
				t.Errorf("%q, %d left", got, w.left("sonarr"))
			}
		})
	}
}

// The names of a path are asked from the file up, each for itself: the first that leads to
// a torrent counts, and one that too many have says nothing.
func TestImportAsksThePathUpwards(t *testing.T) {
	file := sized("a.mkv", 9)
	many := func(w *arrWorld, name string) {
		for n := range 9 {
			w.has(hashOf(fmt.Sprint(n)), name, sized("other.mkv", 5))
		}
	}
	for _, tc := range []struct {
		name string
		path string
		has  func(w *arrWorld)
		want string
	}{
		{"a folder above that many have", "/downloads/films/A.Film-GRP/a.mkv", func(w *arrWorld) {
			many(w, "films")
			w.has(hashOf("a"), "A.Film-GRP", file)
		}, hashOf("a")},
		{"many have the nearest", "/downloads/A.Film-GRP/Season 1/a.mkv", func(w *arrWorld) {
			many(w, "Season 1")
			w.has(hashOf("a"), "A.Film-GRP", file)
		}, hashOf("a")},
		{"two of them lead somewhere", "/downloads/films/A.Film-GRP/a.mkv", func(w *arrWorld) {
			w.has(hashOf("a"), "films", file)
			w.has(hashOf("b"), "A.Film-GRP", file)
		}, hashOf("b")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			tc.has(w)
			w.came[3] = keep.ImportCopy{From: []string{tc.path}}
			w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
			w.confirm("radarr", keep.ImportConfirm{})
			if got := w.of(film); got != tc.want {
				t.Error(got)
			}
		})
	}
}

// What cannot be told of one torrent holds its row up for ten tries and no longer: then what
// was found is bound, and the title of that torrent is a missing one, or not kept if it is
// not wanted.
func TestImportGoesOnWithoutOneTorrent(t *testing.T) {
	a, e := hashOf("a"), hashOf("e")
	unclear := map[string]func(w *arrWorld){
		"in an unknown state": func(w *arrWorld) { w.accounts[0].Uncertain = map[string]bool{e: true} },
		"its files are not listed yet": func(w *arrWorld) {
			w.has(e, "x", sized("Signal.S01E02.mkv", 12))
			w.unread[e] = debrid.ErrFilesIncomplete
		},
		"its files are not told": func(w *arrWorld) {
			w.has(e, "x", sized("Signal.S01E02.mkv", 12))
			w.unread[e] = errDown
		},
		"its numbers are not known": func(w *arrWorld) { w.unnumbered[e] = true },
	}
	for name, setup := range unclear {
		t.Run(name, func(t *testing.T) {
			w := newArrWorld(t)
			w.signal(1)
			w.has(a, "Signal.S01-GRP", signalPack(1)...)
			setup(w)
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12)}
			w.came[11], w.came[12], w.came[3] = keep.ImportCopy{Hash: a}, keep.ImportCopy{Hash: e}, keep.ImportCopy{Hash: e}
			at := executionTime
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
			w.begin("one", signalItem(true, keep.Policy{All: true, Future: true}), arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 12}), arrFilm(8, 71, false, keep.ImportCopy{File: 3, Size: 12}))
			check(t, w.service.ConfirmImport(t.Context(), arrOwner, "one", keep.ImportConfirm{}))
			for turn := range 10 {
				w.next()
				if turn < 9 {
					if sum := must(w.service.Import(t.Context(), arrOwner, "one", keep.ImportConfirm{})); sum.Titles != 3 || sum.Waits != 3 || sum.WaitsFor != nil {
						t.Fatalf("after %d: %+v", turn+1, sum)
					}
				}
				at = at.Add(11 * time.Minute)
			}
			got := []string{w.of(core.EpisodeKey(5, 1, 1)), w.of(core.EpisodeKey(5, 1, 2)), w.of(film), w.of(core.MovieKey(71))}
			if want := []string{a, "", "missing", "not kept"}; !slices.Equal(got, want) || w.left("one") != 0 {
				t.Errorf("%q, %d left", got, w.left("one"))
			}
		})
	}
}

// What is kept already stays as it is, whatever the server says of it.
func TestImportLeavesWhatIsKept(t *testing.T) {
	w := newArrWorld(t)
	w.signal(1)
	ctx := t.Context()
	must(w.Store.Add(ctx, keep.Keep{TitleKey: film, Profile: "Mine"}, keep.Reason{Reason: "owner", Source: "2"}))
	must(w.Store.Add(ctx, keep.Keep{TitleKey: arrShow, Scope: keep.ScopeShow, Profile: "Mine", Monitor: []byte(`{"seasons":[1],"future":false}`)}, keep.Reason{Reason: "owner", Source: "2"}))
	must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_titles SET look_at=NULL`)) // its pass was
	before := must(w.Store.List(ctx))
	w.came[3] = keep.ImportCopy{Hash: hashOf("a")}
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	sum := w.begin("both", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}), signalItem(true, keep.Policy{All: true, Future: true}), arrFilm(8, 71, true))
	if sum.Kept != 2 || sum.Films != 1 {
		t.Fatalf("summary %+v", sum)
	}
	w.confirm("both", keep.ImportConfirm{Profiles: map[int]string{4: "Theirs"}})
	after := must(w.Store.List(ctx))
	if w.left("both") != 0 || len(after) != 3 || w.of(core.MovieKey(71)) != "missing" {
		t.Fatalf("%d left, %+v", w.left("both"), after)
	}
	for i, k := range before {
		if fmt.Sprintf("%+v", k) != fmt.Sprintf("%+v", after[i]) || len(must(w.Store.Reasons(ctx, k.ID))) != 1 {
			t.Errorf("%+v became %+v", k, after[i])
		}
	}
}

// What is found can be a torrent that Keep holds for another title: it is held once, on the
// one route it has, and the other title stays as it is.
func TestImportOntoAHeldTorrent(t *testing.T) {
	w := newArrWorld(t)
	ctx := t.Context()
	w.signal(1)
	w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
	w.has(hashOf("b"), "x", sized("a.mkv", 9))
	w.came[3], w.came[4], w.came[11] = keep.ImportCopy{Hash: hashOf("b")}, keep.ImportCopy{Hash: hashOf("b")}, keep.ImportCopy{Hash: hashOf("a")}
	// A person has the second episode from it, which Ether added.
	two := must(w.Store.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(5, 1, 2), Profile: "Mine"}, keep.Reason{Reason: "owner", Source: "2"}))
	hold := must(w.Store.PutHold(ctx, keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf("a"), VaultKey: string(vault.TorrentKey(hashOf("a"))), Name: "Signal.S01-GRP"}))
	check(t, w.Store.PutRoute(ctx, keep.Route{HoldID: hold.ID, ProviderID: arrOne, AccountFP: arrOne + " user", ItemID: "item aaaa", Origin: keep.OriginAdded, Status: keep.RoutePresent, Selection: keep.Selection{All: true}, SeenAt: executionTime}))
	b := must(w.Store.Bindings(ctx, two.ID))[0]
	check(t, w.Store.Bind(ctx, keep.Binding{KeepID: two.ID, KeepRevision: two.Revision, TitleKey: two.TitleKey, Revision: b.Revision, HoldID: hold.ID, BoundBy: keep.BoundByAdd, FilePath: "Signal.S01E02.mkv", BoundAt: executionTime}))
	before := must(w.Store.Bindings(ctx, two.ID))[0]

	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 0), arrEpisode(1, 3, true, 0)}
	w.begin("both", signalItem(true, keep.Policy{All: true, Future: true}), arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}), arrFilm(8, 71, true, keep.ImportCopy{File: 4, Size: 9}))
	w.confirm("both", keep.ImportConfirm{})
	for key, want := range map[core.RatingKey]string{film: hashOf("b"), core.MovieKey(71): hashOf("b"), core.EpisodeKey(5, 1, 1): hashOf("a"), core.EpisodeKey(5, 1, 3): ""} {
		if got := w.of(key); got != want {
			t.Errorf("%d: %s, want %s", key, got, want)
		}
	}
	if after := must(w.Store.Bindings(ctx, two.ID))[0]; fmt.Sprintf("%+v", after) != fmt.Sprintf("%+v", before) {
		t.Errorf("the person's copy: %+v, was %+v", after, before)
	}
	var holds, routes, whole int
	check(t, dbOf(w.Store).QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM keep_holds),(SELECT COUNT(*) FROM keep_routes),(SELECT COUNT(*) FROM keep_routes WHERE item_id='item aaaa' AND status='present')`).Scan(&holds, &routes, &whole))
	if holds != 2 || routes != 2 || whole != 1 {
		t.Errorf("%d holds on %d routes, %d whole", holds, routes, whole)
	}
}

// A second import brings what is new alone, and of two servers with one film the first
// one's counts.
func TestImportAgainAndFromTwo(t *testing.T) {
	w := newArrWorld(t)
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	w.came[3] = keep.ImportCopy{Hash: hashOf("a")}
	one := arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9})
	check(t, w.service.BeginImport(t.Context(), arrOwner, "hd", "", []keep.ImportItem{one}))
	check(t, w.service.BeginImport(t.Context(), arrOwner, "uhd", "", []keep.ImportItem{one}))
	w.next()
	w.confirm("hd", keep.ImportConfirm{Profiles: map[int]string{4: "First"}})
	w.confirm("uhd", keep.ImportConfirm{Profiles: map[int]string{4: "Second"}})
	if k := must(w.Store.Find(t.Context(), film, keep.ScopeTitle, keep.AutoSlot)); k.Profile != "First" || w.of(film) != hashOf("a") || w.left("uhd") != 0 {
		t.Fatalf("%+v", k)
	}
	sum := w.begin("hd", one, arrFilm(8, 71, true))
	if sum.Kept != 1 || sum.Films != 1 {
		t.Errorf("again: %+v", sum)
	}
	w.confirm("hd", keep.ImportConfirm{})
	if got := w.of(core.MovieKey(71)); got != "missing" || len(must(w.Store.List(t.Context()))) != 2 {
		t.Error(got)
	}
}

// What goes on failing once an import is confirmed: ten times in a row end the look, and
// then the title is an ordinary missing one, or left out if it cannot be kept. Only an
// account that cannot be read is waited for as long as it takes.
func TestImportWhatGoesOnFailing(t *testing.T) {
	const turns = 10
	one := keep.ImportCopy{File: 3, Size: 9}
	wanted, unwanted := arrFilm(7, 70, true, one), arrFilm(7, 70, false, one)
	show, first := signalItem(true, keep.Policy{All: true, Future: true}), core.EpisodeKey(5, 1, 1)
	stale := func(w *arrWorld, failed func()) {
		w.RemovalStarted = func(context.Context, string, string, string) (bool, error) {
			failed()
			return false, keep.ErrStale
		}
	}
	episodes := func(why error) func(*arrWorld, func()) {
		return func(w *arrWorld, failed func()) {
			w.lists = func() error { failed(); return why }
		}
	}
	for _, tc := range []struct {
		name  string
		item  keep.ImportItem
		key   core.RatingKey
		fails func(w *arrWorld, failed func())
		want  string
		times int // that it failed, 0 for without an end
		waits []string
	}{
		{"a film, stale", wanted, film, stale, "missing", turns, nil},
		{"a film that is not wanted, stale", unwanted, film, stale, "not kept", turns, nil},
		{"a show, stale", show, first, stale, "", turns, nil},
		{"a film whose files are not told", wanted, film, func(w *arrWorld, failed func()) {
			w.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { failed(); return nil, errDown }
		}, "missing", turns, nil},
		{"a film without a profile", wanted, film, func(w *arrWorld, failed func()) {
			w.service.ProfileFor = func(context.Context, int64, core.RatingKey) (string, error) { failed(); return "", core.ErrNotFound }
		}, "not kept", turns + 1, nil},
		{"a show the catalogue does not know", show, first, episodes(core.ErrNotFound), "not kept", turns + 1, nil},
		{"a show, and the catalogue does not answer", show, first, episodes(errDown), "not kept", turns + 1, nil},
		{"a film, and the account cannot be read", wanted, film, func(w *arrWorld, _ func()) {
			w.accounts[0].Err = errDown
			w.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, errDown }
		}, "not kept", 0, []string{arrOne}},
		{"a film, and the names cannot be read", withoutHash(wanted), film, func(w *arrWorld, _ func()) { w.names[0].Err = errDown }, "not kept", 0, []string{arrOne}},
		{"a show, and the account asks for time", show, first, func(w *arrWorld, _ func()) {
			w.accounts[0].Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return nil, debrid.ErrRateLimited
			}
		}, "not kept", 0, []string{arrOne}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			w.signal(1)
			w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
			w.has(hashOf("b"), "x", sized("a.mkv", 9))
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11)}
			w.came[11], w.came[3] = keep.ImportCopy{Hash: hashOf("a")}, keep.ImportCopy{Hash: hashOf("b")}
			if tc.item.Name == noHash {
				w.came[3] = keep.ImportCopy{Name: "A.Film.2020-GRP"}
			}
			at, times := executionTime, 0
			w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
			w.begin("one", tc.item)
			tc.fails(w, func() { times++ })
			w.term()
			check(t, w.service.ConfirmImport(t.Context(), arrOwner, "one", keep.ImportConfirm{}))
			var sum keep.ImportSummary
			for range 3 * turns {
				w.next()
				if s, err := w.service.Import(t.Context(), arrOwner, "one", keep.ImportConfirm{}); err == nil {
					sum = s
				}
				at = at.Add(11 * time.Minute)
			}
			if got := w.of(tc.key); got != tc.want || times != tc.times || (w.left("one") > 0) != (tc.times == 0) {
				t.Errorf("%q, %d left, failed %d times", got, w.left("one"), times)
			}
			if !slices.Equal(sum.WaitsFor, tc.waits) {
				t.Errorf("waits for %v", sum.WaitsFor)
			}
			if tc.waits == nil {
				return
			}
			// It goes on once the account can be read again.
			w.accounts[0].Err, w.names[0].Err = nil, nil
			w.accounts[0].Files = func(_ context.Context, hash, _ string) ([]debrid.KeepFile, error) { return w.files[hash], nil }
			w.term()
			w.next()
			if got := w.of(tc.key); got == "not kept" || w.left("one") != 0 {
				t.Errorf("%q afterwards, %d left", got, w.left("one"))
			}
		})
	}
}

const noHash = "A Film Without A Hash"

func withoutHash(i keep.ImportItem) keep.ImportItem {
	i.Name = noHash
	return i
}

// An import that is cut off at any point goes on where it was. Every piece is done by
// another term, and one of the answers it gets or of the bindings it writes is missing:
// what the piece did before that stays.
func TestImportGoesOnAfterARestart(t *testing.T) {
	down := errors.New("cut")
	run := func(t *testing.T, cut int) (points int) {
		w := newArrWorld(t)
		w.signal(1)
		w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
		w.has(hashOf("b"), "x", sized("a.mkv", 9))
		w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 13)}
		for _, id := range []int{11, 12, 13} {
			w.came[id] = keep.ImportCopy{Hash: hashOf("a")}
		}
		w.came[3] = keep.ImportCopy{Hash: hashOf("b")}
		ctx, at := t.Context(), executionTime
		w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
		w.ask = func() error {
			if points++; points-1 == cut {
				return down
			}
			return nil
		}
		defer w.Store.OnEvidenceTx(func(context.Context, *sql.Tx, []string) error { return w.ask() })()
		check(t, w.service.BeginImport(ctx, arrOwner, "both", "", []keep.ImportItem{signalItem(true, keep.Policy{All: true, Future: true}), arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9})}))
		confirmed := false
		for range 60 {
			w.term()
			did, _, err := w.turn.Next(ctx)
			if err != nil && !errors.Is(err, down) {
				t.Fatal(err)
			}
			if !did && !confirmed {
				confirmed = true
				check(t, w.service.ConfirmImport(ctx, arrOwner, "both", keep.ImportConfirm{}))
			}
			at = at.Add(11 * time.Minute)
		}
		if w.left("both") != 0 || w.of(film) != hashOf("b") {
			t.Fatalf("%d left, film %s", w.left("both"), w.of(film))
		}
		for ep := 1; ep <= 3; ep++ {
			if got := w.of(core.EpisodeKey(5, 1, ep)); got != hashOf("a") {
				t.Errorf("episode %d: %s", ep, got)
			}
		}
		return points
	}
	points := run(t, -1)
	if points < 10 {
		t.Fatalf("%d points", points)
	}
	for cut := range points {
		t.Run(fmt.Sprint(cut), func(t *testing.T) { run(t, cut) })
	}
}

// The date a title has here keeps nobody from binding its copy: it is there.
func TestImportTakesAFilmThatIsNotOutHere(t *testing.T) {
	w := newArrWorld(t)
	title := w.Title
	w.Title = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		out, err := title(ctx, key)
		if err == nil {
			out.Year, out.Released = executionTime.Year()+1, executionTime.AddDate(1, 0, 0)
		}
		return out, err
	}
	w.term()
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	w.came[3] = keep.ImportCopy{Hash: hashOf("a")}
	w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
	w.confirm("radarr", keep.ImportConfirm{})
	if got := w.of(film); got != hashOf("a") {
		t.Error(got)
	}
}

// Every title of the server is in one number of the summary and in no other, and the
// numbers of files and episodes are of what is recognized.
func TestImportSummaryIsTheLibrary(t *testing.T) {
	w := newArrWorld(t)
	w.signal(1)
	ctx := t.Context()
	must(w.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(75), Profile: "Mine"}, keep.Reason{Reason: "owner", Source: "2"}))
	idle := func(i keep.ImportItem) keep.ImportItem { i.Problem = keep.ImportIdle; return i }
	for id := 1; id <= 9; id++ {
		w.came[id] = keep.ImportCopy{Hash: hashOf(fmt.Sprint(id))}
	}
	of := func(file int) keep.ImportCopy { return keep.ImportCopy{File: file, Size: 9} } // from 20 on they are only on a disk
	w.shows[1] = []keep.ImportEpisode{arrEpisode(1, 1, true, 5), arrEpisode(1, 2, true, 20), arrEpisode(1, 3, false, 6), {TVDB: 9, Season: 7, Episode: 1, Wanted: true, File: 7}}
	w.shows[2] = []keep.ImportEpisode{arrEpisode(1, 1, false, 8)}
	w.shows[3] = []keep.ImportEpisode{arrEpisode(1, 1, false, 21)}
	show := func(item int, wanted bool, tvdb int64) keep.ImportItem {
		i := signalItem(wanted, keep.Policy{All: true})
		i.Item, i.IDs.TVDB = item, tvdb
		return i
	}
	items := []keep.ImportItem{
		show(1, true, 5), show(2, false, 5), show(3, false, 5), show(4, true, 99), idle(show(5, false, 5)),
		arrFilm(10, 70, true), arrFilm(11, 71, true, of(1)), arrFilm(12, 72, true, of(22)),
		arrFilm(13, 73, false, of(2)), arrFilm(14, 74, false, of(23)),
		arrFilm(15, 75, true, of(3)), arrFilm(16, 0, true, of(4)), idle(arrFilm(17, 77, false)),
	}
	sum := w.begin("all", items...)
	want := keep.ImportSummary{Which: sum.Which, Titles: 13, Read: 13, Ready: true, Films: 3, Shows: 1, Loose: 2, Idle: 4, Kept: 1, LeftOut: 2,
		Episodes: 2, Files: 2, Disk: 2, Unwanted: 3, Profiles: map[int]int{0: 2, 4: 4},
		Unknown: []keep.ImportLeftOut{{Name: "Signal", Why: keep.ImportUnknown, Episodes: []string{"S07E01"}, Of: 1}, {Name: "Signal", Why: keep.ImportUnknown}, {Name: "A Film", Year: 2020, Why: keep.ImportUnknown}}}
	if fmt.Sprintf("%+v", sum) != fmt.Sprintf("%+v", want) {
		t.Errorf("got  %+v\nwant %+v", sum, want)
	}
	if n := sum.Films + sum.Shows + sum.Loose + sum.Idle + sum.Kept + sum.LeftOut; n != len(items) || n != sum.Titles {
		t.Errorf("%d titles in the numbers, %d there", n, len(items))
	}
	w.confirm("all", keep.ImportConfirm{})
	if w.left("all") != 0 {
		t.Errorf("%d left", w.left("all"))
	}
}

// A history that was not read to its end is said if a file may be missing by it.
func TestImportSaysAHistoryIsCut(t *testing.T) {
	for _, said := range []bool{true, false} {
		w := newArrWorld(t)
		w.cut = true
		if said {
			w.came[3] = keep.ImportCopy{Hash: hashOf("a")}
		}
		if sum := w.begin("radarr", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9})); !sum.Ready || sum.Unsaid == said || sum.Files+sum.Disk != 1 {
			t.Errorf("said %t: %+v", said, sum)
		}
	}
}

// An episode that is on for nothing but its copy is never left on without it: whatever
// comes between keeping its show and binding, it is switched off again, or the show let go
// if it is kept for nothing else. What is wanted stays, and is searched for.
func TestImportLeavesNothingOnWithoutItsCopy(t *testing.T) {
	a, c, open := hashOf("a"), hashOf("c"), ""
	gone := func(w *arrWorld, hashes ...string) {
		for _, h := range hashes {
			w.accounts[0].Items[h] = nil
		}
	}
	stale := func(w *arrWorld) {
		w.RemovalStarted = func(context.Context, string, string, string) (bool, error) { return false, keep.ErrStale }
	}
	stop := func(w *arrWorld) { check(w.T, w.service.StopImport(w.Context(), arrOwner, "sonarr")) }
	for _, tc := range []struct {
		name    string
		between func(w *arrWorld)
		want    [2]string // the wanted one and the other
		alone   string    // the other in a show that is not wanted
	}{
		{"nothing", func(*arrWorld) {}, [2]string{a, c}, c},
		{"its copy is gone", func(w *arrWorld) { gone(w, c) }, [2]string{a, "not kept"}, "not kept"},
		{"the bind goes on failing", stale, [2]string{open, "not kept"}, "not kept"},
		{"it is not to be bound any more", func(w *arrWorld) { // which is no failure
			w.Bars = func(_ core.RatingKey, r core.Release) bool { return r.InfoHash == c }
		}, [2]string{a, "not kept"}, "not kept"},
		{"it is stopped", stop, [2]string{a, c}, c},
		{"it is stopped, and its copy is gone", func(w *arrWorld) { stop(w); gone(w, c) }, [2]string{a, "not kept"}, "not kept"},
		{"it is stopped, and the bind fails", func(w *arrWorld) { stop(w); stale(w) }, [2]string{open, "not kept"}, "not kept"},
		{"it is stopped, and the account cannot be read", func(w *arrWorld) { stop(w); gone(w, a, c); w.accounts[0].Err = errDown }, [2]string{open, "not kept"}, "not kept"},
		{"it is stopped, and nobody says what the torrent is", func(w *arrWorld) { stop(w); gone(w, c); w.accounts[0].Uncertain = map[string]bool{c: true} }, [2]string{a, "not kept"}, "not kept"},
	} {
		for _, wanted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%t", tc.name, wanted), func(t *testing.T) {
				w := newArrWorld(t)
				w.signal(3)
				w.has(a, "Signal.S01E01", signalPack(1)[0])
				w.has(c, "Signal.S03E01", signalPack(3)[0])
				w.came[11], w.came[31] = keep.ImportCopy{Hash: a}, keep.ImportCopy{Hash: c}
				w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, wanted, 11), arrEpisode(3, 1, false, 31)}
				p := keep.Policy{Seasons: []int{1}}
				if !wanted {
					w.shows[4], p = w.shows[4][1:], keep.Policy{All: true, Future: true}
				}
				at, cut := executionTime, false
				w.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
				w.begin("sonarr", signalItem(wanted, p), arrFilm(8, 71, true))
				w.lists = func() error {
					var kept int
					check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_imports WHERE step=?`, keep.ImportKept).Scan(&kept))
					if cut || kept == 0 {
						return nil
					}
					cut = true
					tc.between(w)
					w.term()
					return errDown
				}
				check(t, w.service.ConfirmImport(t.Context(), arrOwner, "sonarr", keep.ImportConfirm{}))
				for range 12 {
					w.next()
					at = at.Add(11 * time.Minute)
				}
				if !cut || w.left("sonarr") != 0 {
					t.Fatalf("cut %t, %d left", cut, w.left("sonarr"))
				}
				show, err := w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot)
				check(t, err)
				// Already now, for the season can have its turn before the show's pass.
				if other := w.of(core.EpisodeKey(5, 3, 1)); wanted && other != tc.want[1] {
					t.Errorf("before the pass %q", other)
				}
				if _, _, err := w.Store.ReconcileShow(t.Context(), show.ID, w.turn.Episodes, 100); err != nil {
					t.Fatal(err)
				}
				one, other := w.of(core.EpisodeKey(5, 1, 1)), w.of(core.EpisodeKey(5, 3, 1))
				if wanted && [2]string{one, other} != tc.want || !wanted && (one != "not kept" || other != tc.alone) {
					t.Errorf("%q, %q", one, other)
				}
				if _, err := w.Store.Find(t.Context(), arrShow, keep.ScopeShow, keep.AutoSlot); (err == nil) != (wanted || tc.alone == c) {
					t.Errorf("the show: %v", err)
				}
			})
		}
	}
}

// What came from Usenet cannot be taken over, and is not searched for unasked: its titles are
// left out as they are, also a show that has the rest of its copies, and the next import finds
// them again. Everything else of the library comes as always.
func TestImportLeavesUsenetOut(t *testing.T) {
	library := func(w *arrWorld) []keep.ImportItem {
		w.signal(1)
		a, b := hashOf("a"), hashOf("b")
		w.has(a, "A.Film", sized("a.film.mkv", 9))
		w.has(b, "Signal.S01E01", sized("Signal.S01E01.mkv", 11))
		w.came = map[int]keep.ImportCopy{1: {Hash: a}, 2: {Other: true, Name: "B.Film"}, 3: {Other: true}, 4: {Name: "D.Film"}, 11: {Hash: b}, 12: {Other: true}, 13: {Other: true}}
		w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, false, 13)}
		of := func(file int) keep.ImportCopy { return keep.ImportCopy{File: file, Size: 9} }
		return []keep.ImportItem{signalItem(true, keep.Policy{All: true, Future: true}),
			arrFilm(10, 70, true, of(1)), arrFilm(11, 71, true, of(2)), arrFilm(12, 72, false, of(3)), arrFilm(13, 73, true, of(4)), arrFilm(14, 74, true)}
	}
	for _, tc := range []struct {
		name     string
		as       keep.ImportConfirm
		films    int
		episodes string // the states of the show's
		usenet   string // that of its film
	}{
		{"unasked", keep.ImportConfirm{}, 3, hashOf("b") + " not kept not kept", "not kept"},
		{"asked for", keep.ImportConfirm{Usenet: true}, 4, hashOf("b") + "  not kept", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			items := library(w)
			w.begin("one", items...)
			sum := must(w.service.Import(t.Context(), arrOwner, "one", tc.as))
			want := []keep.ImportLeftOut{{Name: "Signal", Of: 1}, {Name: "A Film", Year: 2020}}
			if !slices.EqualFunc(sum.Usenet, want, func(a, b keep.ImportLeftOut) bool { return fmt.Sprint(a) == fmt.Sprint(b) }) || sum.Films != tc.films || sum.Untold != 1 {
				t.Errorf("%+v", sum)
			}
			n := sum.Films + sum.Shows + sum.Loose + sum.Idle + sum.Kept + sum.LeftOut
			if !tc.as.Usenet {
				n++ // the film
			}
			if n != len(items) {
				t.Errorf("%d titles in the numbers of %d", n, len(items))
			}
			w.confirm("one", tc.as)
			var states []string
			for e := 1; e <= 3; e++ {
				states = append(states, w.of(core.EpisodeKey(5, 1, e)))
			}
			if got := strings.Join(states, " "); got != tc.episodes {
				t.Errorf("the show: %s", got)
			}
			for id, want := range map[int64]string{70: hashOf("a"), 71: tc.usenet, 72: "not kept", 73: "missing", 74: "missing"} {
				if got := w.of(core.MovieKey(id)); got != want {
					t.Errorf("film %d: %s, want %s", id, got, want)
				}
			}
			if w.left("one") != 0 {
				t.Errorf("%d left", w.left("one"))
			}
			again := w.begin("one", items...)
			if n := map[bool]int{false: 1}[tc.as.Usenet]; len(again.Usenet) != n || again.Kept != map[bool]int{false: 4, true: 5}[tc.as.Usenet] {
				t.Errorf("a second import: %+v", again)
			}
		})
	}
}

// A show whose files are all from Usenet comes in all the same, for what is new of it. The
// episodes are there and switched off, and a person can switch each on.
func TestImportShowAllFromUsenet(t *testing.T) {
	w := newArrWorld(t)
	w.signal(1)
	w.came = map[int]keep.ImportCopy{11: {Other: true}, 12: {Other: true}, 13: {Other: true}}
	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 13)}
	show := signalItem(true, keep.Policy{All: true, Future: true})
	if sum := w.begin("one", show); sum.Shows != 1 || sum.Episodes != 0 || sum.Files != 0 || len(sum.Usenet) != 1 || sum.Usenet[0].Of != 3 {
		t.Fatalf("%+v", sum)
	}
	w.confirm("one", keep.ImportConfirm{})
	for e := 1; e <= 3; e++ {
		if got := w.of(core.EpisodeKey(5, 1, e)); got != "not kept" {
			t.Errorf("episode %d: %s", e, got)
		}
	}
	policy, choices := w.wanted()
	if !strings.Contains(policy, `"future":true`) && !strings.Contains(policy, `"all":true`) || len(choices) != 3 {
		t.Errorf("%s, %v", policy, choices)
	}
	if sum := w.begin("one", show); sum.Kept != 1 || len(sum.Usenet) != 0 {
		t.Errorf("a second import: %+v", sum)
	}
}

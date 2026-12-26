package resolver

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A torrent the owner blocks for a title is blocked in every row of it: the
// source's, another source's, and the library's own. The console shows each
// of those rows as blocked, Play takes none of them, and unblocking any of
// them lifts it.
func TestTitleBlockHoldsForTheTorrent(t *testing.T) {
	const name, packName = "The.Signal.1999.1080p.WEB-DL.H264-GRP", "Boundary.Bay.S01.1080p.WEB-DL.H264-GRP"
	hash := strings.Repeat("ab", 20)
	source := func(id, name string) core.Release {
		r := rel(id, name, 8000)
		r.IndexerID = "indexer of " + id
		return r
	}
	movie, pack := torrent(source("first", name)), torrent(source("first", packName))
	third := *episodeTitle()
	target := core.ReleaseTarget{Season: 1, Episode: 3}
	record := func(r core.Release, file string) vault.PutRequest {
		return vault.TorrentRecord(r, []vault.TorrentFile{{Path: file, Size: 8000 << 20}}, nil)
	}
	for _, tc := range []struct {
		name   string
		title  *core.Title
		listed []core.Release // by the sources; all of one torrent
		stored []vault.PutRequest
		ids    []string // that torrent's rows for the title
	}{
		{name: "torrent", title: matrixTitle(), listed: []core.Release{movie}, stored: []vault.PutRequest{record(movie, name+".mkv")}, ids: []string{"first", "vault-bt:" + hash}},
		{name: "torrent of two sources, one stored", title: matrixTitle(), listed: []core.Release{movie, torrent(source("second", name))},
			stored: []vault.PutRequest{record(movie, name+".mkv")}, ids: []string{"second", "first", "vault-bt:" + hash}},
		{name: "torrent only in the library", title: matrixTitle(), stored: []vault.PutRequest{record(movie, name+".mkv")}, ids: []string{"vault-bt:" + hash}},
		{name: "season pack", title: &third, listed: []core.Release{pack}, stored: []vault.PutRequest{record(pack, "Boundary.Bay.S01E03.mkv")},
			ids: []string{core.TargetReleaseID("first", target), core.TargetReleaseID("vault-bt:"+hash, target)}},
	} {
		for i, id := range tc.ids {
			t.Run(fmt.Sprintf("%s/%d", tc.name, i), func(t *testing.T) {
				ctx := t.Context()
				db := store.OpenTest(t)
				library, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db})
				if err != nil {
					t.Fatal(err)
				}
				for _, put := range tc.stored {
					key, err := library.Put(ctx, put)
					if err == nil {
						err = library.MarkHealth(ctx, key, vault.HealthOK)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				spare := source("spare", "The.Signal.1999.720p.WEB-DL.H264-OTHER")
				if tc.title.Type == core.TypeEpisode {
					spare = source("spare", "Boundary.Bay.S01E03.720p.WEB-DL.H264-OTHER")
				}
				spare.Size = 1 << 30
				open := func() (*Service, http.Handler) {
					idx := &torrentIndexer{fakeIndexer: &fakeIndexer{releases: append(slices.Clone(tc.listed), spare)}}
					s := New(idx, fakeHealth{}, db, testCfg(), Options{Vault: library})
					t.Cleanup(func() { _ = s.Close() })
					return s, s.ConsoleHandler(ConsoleDeps{Catalog: fakeCatalog{titles: map[core.RatingKey]*core.Title{tc.title.Key: tc.title}}})
				}
				s, console := open()
				call := func(method, path, body string) []byte {
					t.Helper()
					w := httptest.NewRecorder()
					console.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
					if w.Code >= 300 {
						t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
					}
					return w.Body.Bytes()
				}
				look := func(when string, blocked bool) (rows []string) {
					t.Helper()
					var got ConsoleSearch
					if err := json.Unmarshal(call(http.MethodPost, "/search?key="+tc.title.Key.String(), ""), &got); err != nil {
						t.Fatal(err)
					}
					for _, r := range got.Releases {
						if want := blocked && r.Release.ID != "spare"; r.TitleBlocked != want || r.Rejected != want {
							t.Errorf("%s: console shows %s blocked %v, rejected %v (%s)", when, r.Release.ID, r.TitleBlocked, r.Rejected, r.Reason)
						}
						if r.Release.ID != "spare" {
							rows = append(rows, r.Release.ID)
						}
					}
					if len(rows) == 0 {
						t.Errorf("%s: the console does not list the release", when)
					}
					res, err := s.Resolve(ctx, core.ResolveRequest{Title: tc.title, Client: webCaps()})
					if err != nil {
						t.Fatalf("%s: play: %v", when, err)
					}
					plays := []string{res.Release.ID}
					for _, r := range res.Alternates {
						plays = append(plays, r.ID)
					}
					if slices.ContainsFunc(plays, func(id string) bool { return slices.Contains(tc.ids, id) }) == blocked {
						t.Errorf("%s: plays %v", when, plays)
					}
					return rows
				}
				look("before", false)
				call(http.MethodPut, "/title-blocks/"+tc.title.Key.String(), fmt.Sprintf(`{"releaseId":%q,"name":%q,"blocked":true}`, id, name))
				look("blocked", true)
				s, console = open()
				rows := look("blocked, after a restart", true)
				shown := rows[0] // the row the owner unblocks can be another one
				if j := slices.IndexFunc(rows, func(row string) bool { return row != id }); j >= 0 {
					shown = rows[j]
				}
				call(http.MethodPut, "/title-blocks/"+tc.title.Key.String(), fmt.Sprintf(`{"releaseId":%q,"blocked":false}`, shown))
				look("unblocked", false)
			})
		}
	}
}

// in is the episode of a pack that target selects.
func in(r core.Release, target core.ReleaseTarget) core.Release {
	target.PackID = r.ID
	r.ID, r.Target = core.TargetReleaseID(r.ID, target), &target
	return r
}

// What a block covers, told from memory alone: with no database and no
// library.
func TestTitleBlockCovers(t *testing.T) {
	hash, other := strings.Repeat("ab", 20), strings.Repeat("cd", 20)
	third, fourth := core.ReleaseTarget{Season: 1, Episode: 3}, core.ReleaseTarget{Season: 1, Episode: 4}
	bt := func(id, hash string) core.Release {
		return core.Release{ID: id, IndexerID: "idx", Protocol: core.ProtocolTorrent, InfoHash: hash}
	}
	nzb := vault.Key("nzb:" + strings.Repeat("1", 64))
	usenet := core.Release{ID: "b", IndexerID: "idx", Protocol: core.ProtocolUsenet, ContentID: string(nzb)}
	stored := vault.ReleaseFor(vault.Entry{Key: vault.TorrentKey(hash), Kind: vault.KindTorrent})
	blocked := titleBlock{torrent: "bt:" + hash}
	const title, elsewhere = core.RatingKey(1), core.RatingKey(2)
	for _, tc := range []struct {
		name  string
		id    string
		block titleBlock
		rel   core.Release
		want  bool
	}{
		{"its own row", "a", blocked, bt("a", hash), true},
		{"another source's row", "a", blocked, bt("b", hash), true},
		{"another source's row, hash in the GUID", "a", blocked, core.Release{ID: "b", GUID: "btih:" + hash + "/2"}, true},
		{"the library's row", "a", blocked, stored, true},
		{"the library's ID alone", "a", blocked, core.Release{ID: "vault-bt:" + hash}, true},
		{"an episode of the pack", "a", blocked, in(bt("b", hash), third), true},
		{"an episode of the library's pack, no hash", "a", blocked, in(core.Release{ID: "vault-bt:" + hash}, third), true},
		{"the same episode counted otherwise", core.TargetReleaseID("a", third), blocked, in(bt("a", hash), fourth), true},
		{"another torrent", "a", blocked, bt("b", other), false},
		{"another torrent under the same ID", "a", blocked, bt("a", other), true},
		{"its own row without a hash", "a", blocked, bt("a", ""), true},
		{"another row without a hash", "a", blocked, bt("b", ""), false},
		{"another row without a hash, block without a torrent", "a", titleBlock{}, bt("b", ""), false},
		{"an NZB, its row", "b", titleBlock{}, usenet, true},
		{"an NZB, another indexer's row", "a", titleBlock{}, usenet, false},
		{"an older block, its row", "a", titleBlock{}, bt("a", hash), true},
		{"an older block, the library's row", "a", titleBlock{}, stored, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{titleBlocks: map[core.RatingKey]map[string]titleBlock{title: {tc.id: tc.block}}}
			if got := s.titleReleaseBlocked(title, tc.rel); got != tc.want {
				t.Errorf("blocked %v", got)
			}
			if s.titleReleaseBlocked(elsewhere, tc.rel) {
				t.Error("blocked for another title")
			}
		})
	}
}

// The torrent is found when the owner blocks. What is known for this title
// counts before what another title's search said of the same ID, and a row
// without a hash does not end the search. A reading that fails refuses the
// block; one that finds nothing leaves it to the ID.
func TestTitleBlockFindsTheTorrent(t *testing.T) {
	x, y := strings.Repeat("ab", 20), strings.Repeat("cd", 20)
	row := func(hash string) *core.Release { return &core.Release{ID: "first", InfoHash: hash} }
	for _, tc := range []struct {
		name    string
		id      string
		stored  *core.Release // in the title's search results
		pin     *core.Release
		other   *core.Release // found last, for another title
		torrent string
		fails   bool
	}{
		{name: "a recent row names it", other: row(x), torrent: "bt:" + x},
		{name: "the title's row, another title's differs", stored: row(x), other: row(y), torrent: "bt:" + x},
		{name: "the title's pin, another title's row differs", pin: row(x), other: row(y), torrent: "bt:" + x},
		{name: "the title's row has no hash", stored: row(""), other: row(x), torrent: "bt:" + x},
		{name: "the last row has no hash", stored: row(x), other: row(""), torrent: "bt:" + x},
		{name: "the library's ID names it", id: "vault-bt:" + x, torrent: "bt:" + x},
		{name: "nobody knows it", other: row("")},
		{name: "the stored row cannot be read", other: row(x), fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, title := t.Context(), matrixTitle()
			s := New(&fakeIndexer{}, fakeHealth{}, openTestDB(t), testCfg(), Options{})
			t.Cleanup(func() { _ = s.Close() })
			if tc.stored != nil {
				storeResult(t, s, title.Key, *tc.stored)
			}
			if tc.fails {
				if _, err := s.db.ExecContext(ctx, `INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json) VALUES (?,'first',1,1,'{')`, int64(title.Key)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.pin != nil {
				s.con.pins[title.Key] = Pin{TitleKey: title.Key, Release: *tc.pin}
			}
			if tc.other != nil {
				s.rememberReleases(&core.Title{Key: core.MovieKey(1)}, []core.Release{*tc.other})
			}
			id := cmp.Or(tc.id, "first")
			if err := s.setTitleBlock(ctx, title, id, "name", true, nil); (err != nil) != tc.fails {
				t.Fatal(err)
			}
			for _, when := range []string{"at once", "read back"} {
				b, blocked := s.titleBlocks[title.Key][id]
				if blocked == tc.fails || b.torrent != tc.torrent {
					t.Errorf("%s: blocked %v, %+v", when, blocked, b)
				}
				s.titleBlocks = nil
				s.loadTitleBlocks(ctx)
			}
		})
	}
}

// storeResult puts r among the title's stored search results.
func storeResult(t *testing.T, s *Service, key core.RatingKey, r core.Release) {
	t.Helper()
	data, err := json.Marshal(r)
	if err == nil {
		_, err = s.db.ExecContext(t.Context(), `INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json) VALUES (?,?,1,1,?)`, int64(key), r.ID, string(data))
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Unblocking lifts the ID it is asked for and the blocks of the same torrent:
// the release's own, or the one stored with that block. That goes for what is
// stored and for what this server remembers, each as it is.
func TestUnblockLiftsTheTorrent(t *testing.T) {
	x, y := "bt:"+strings.Repeat("ab", 20), "bt:"+strings.Repeat("cd", 20)
	type blocks map[string]string
	for _, tc := range []struct {
		name       string
		stored     blocks
		remembered blocks // nil: what is stored
		id         string
		left       []string
		still      []string // remembered at once; nil: what is left
		fails      bool
	}{
		{name: "the blocked ID", stored: blocks{"a": x, "b": y}, id: "a", left: []string{"b"}},
		{name: "the library's ID", stored: blocks{"a": x, "b": y}, id: "vault-" + x, left: []string{"b"}},
		{name: "another source's row", stored: blocks{"a": x, "b": y}, id: "row", left: []string{"b"}},
		{name: "two blocks of the torrent, by one's ID, no search", stored: blocks{"a": x, "b": x, "c": y}, id: "a", left: []string{"c"}},
		{name: "blocks of two servers, one not heard of", stored: blocks{"a": x, "b": x, "c": y}, remembered: blocks{"a": x, "c": y}, id: "a", left: []string{"c"}},
		{name: "blocks this server has not heard of", stored: blocks{"a": x, "b": x, "c": y}, remembered: blocks{}, id: "row", left: []string{"c"}, still: []string{}},
		{name: "another server lifted the last one", remembered: blocks{"a": x}, id: "vault-" + x},
		{name: "another server lifted it, another is left", stored: blocks{"b": y}, remembered: blocks{"a": x, "b": y}, id: "row", left: []string{"b"}},
		{name: "remembered of another torrent than stored", stored: blocks{"a": y, "b": y, "c": x}, remembered: blocks{"a": x, "c": x}, id: "vault-" + x, left: []string{"a", "b"}, still: []string{}},
		{name: "the ID was blocked as another torrent", stored: blocks{"row": y, "a": y, "b": x}, id: "row", left: []string{"b"}},
		{name: "without a torrent", stored: blocks{"a": "", "b": ""}, id: "a", left: []string{"b"}},
		{name: "an older block of the library's row", stored: blocks{"vault-" + x: "", "b": ""}, id: "row", left: []string{"b"}},
		{name: "the same, not heard of", stored: blocks{"vault-" + x: "", "b": ""}, remembered: blocks{}, id: "row", left: []string{"b"}, still: []string{}},
		{name: "a row nobody knows", stored: blocks{"a": x}, id: "unknown", left: []string{"a"}, fails: true},
		{name: "a row nobody knows, nothing blocked", id: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, title := t.Context(), matrixTitle()
			s := New(&fakeIndexer{}, fakeHealth{}, openTestDB(t), testCfg(), Options{})
			t.Cleanup(func() { _ = s.Close() })
			storeResult(t, s, title.Key, core.Release{ID: "row", InfoHash: x[3:]})
			// Another title's last search has another torrent under that ID.
			s.rememberReleases(&core.Title{Key: core.MovieKey(1)}, []core.Release{{ID: "row", InfoHash: y[3:]}})
			for id, torrent := range tc.stored {
				if err := s.persistTitleBlock(ctx, title.Key, id, titleBlock{torrent: torrent}, []string{"peer"}); err != nil {
					t.Fatal(err)
				}
			}
			s.loadTitleBlocks(ctx)
			if tc.remembered != nil {
				s.titleBlocks = map[core.RatingKey]map[string]titleBlock{title.Key: {}}
				for id, torrent := range tc.remembered {
					s.titleBlocks[title.Key][id] = titleBlock{torrent: torrent}
				}
			}
			console := s.ConsoleHandler(ConsoleDeps{Catalog: fakeCatalog{titles: map[core.RatingKey]*core.Title{title.Key: title}}})
			w := httptest.NewRecorder()
			console.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/title-blocks/"+title.Key.String(), strings.NewReader(fmt.Sprintf(`{"releaseId":%q,"blocked":false}`, tc.id))))
			if want := map[bool]int{true: http.StatusNotFound, false: http.StatusNoContent}[tc.fails]; w.Code != want {
				t.Fatalf("status %d %s", w.Code, w.Body)
			}
			if tc.fails && !strings.Contains(w.Body.String(), "search again") {
				t.Errorf("answers %s", w.Body)
			}
			still := tc.still
			if still == nil {
				still = tc.left
			}
			if got := slices.Sorted(maps.Keys(s.titleBlocks[title.Key])); !slices.Equal(got, still) {
				t.Errorf("remembers %v, want %v", got, still)
			}
			s.loadTitleBlocks(ctx)
			if got := slices.Sorted(maps.Keys(s.titleBlocks[title.Key])); !slices.Equal(got, tc.left) {
				t.Errorf("left %v, want %v", got, tc.left)
			}
		})
	}
}

// A torrent listed without a hash can turn out to be the blocked one when it
// is prepared. Play passes it over. That is the owner's choice for one title:
// neither the release nor its indexer is marked as failed.
func TestTitleBlockIsNoFailure(t *testing.T) {
	for _, next := range []string{"1080p", "480p"} {
		t.Run("the next one has "+next, func(t *testing.T) { testTitleBlockIsNoFailure(t, next) })
	}
}

func testTitleBlockIsNoFailure(t *testing.T, next string) {
	title, blocked := matrixTitle(), strings.Repeat("ab", 20)
	listed := func(id, quality string, size int64) core.Release {
		r := rel(id, "The.Signal.1999."+quality+".WEB-DL.H264-"+strings.ToUpper(id), size)
		r.Protocol, r.Indexer = core.ProtocolTorrent, "indexer of "+id
		return r
	}
	idx := &hashingIndexer{
		torrentIndexer: &torrentIndexer{fakeIndexer: &fakeIndexer{releases: []core.Release{listed("best", "1080p", 8000), listed("next", next, 7900)}}},
		hashes:         map[string]string{"best": blocked, "next": strings.Repeat("cd", 20)},
	}
	s := New(idx, fakeHealth{}, openTestDB(t), testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	s.titleBlocks = map[core.RatingKey]map[string]titleBlock{title.Key: {"another source's": {torrent: "bt:" + blocked}}}
	res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()})
	if err != nil || res.Release.ID != "next" {
		t.Fatalf("plays %+v, %v", res, err)
	}
	if !slices.ContainsFunc(idx.fetched, func(r core.Release) bool { return r.ID == "best" }) {
		t.Error("the blocked torrent was not tried")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.failedGrabs)+len(s.failedHealth) > 0 || s.reps["indexer of best"].failures > 0 {
		t.Errorf("recorded: grabs %v, health %v, indexer %+v", s.failedGrabs, s.failedHealth, s.reps["indexer of best"])
	}
}

// hashingIndexer learns the torrents' hashes when it prepares them.
type hashingIndexer struct {
	*torrentIndexer
	hashes map[string]string
}

func (x *hashingIndexer) PrepareSources(_ context.Context, releases []core.Release) []core.Release {
	out := slices.Clone(releases)
	for i := range out {
		out[i].InfoHash = x.hashes[out[i].ID]
	}
	return out
}

// A block set again learns its torrent and keeps it.
func TestTitleBlockSetAgain(t *testing.T) {
	ctx, title := t.Context(), matrixTitle()
	s := New(&fakeIndexer{}, fakeHealth{}, openTestDB(t), testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	hash := strings.Repeat("ab", 20)
	for i, known := range []string{"", hash, ""} {
		s.rememberReleases(title, []core.Release{{ID: "a", IndexerID: "idx", Protocol: core.ProtocolTorrent, InfoHash: known}})
		if err := s.setTitleBlock(ctx, title, "a", "name", true, nil); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if got := s.titleReleaseBlocked(title.Key, core.Release{ID: "vault-bt:" + hash}); got != (i > 0) {
				t.Errorf("time %d: the library's row is blocked %v", i, got)
			}
			s.loadTitleBlocks(ctx)
		}
	}
}

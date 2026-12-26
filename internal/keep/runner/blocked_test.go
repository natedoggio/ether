package runner_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// These run a block through everything between the resolver and the provider's API: the
// rule, the pass, the search, the add and what is bound.

var filmNames = []string{"", "Signal", "Harbour"}

func filmAt(k core.RatingKey) *core.Title {
	n := int(k.TMDB())
	return &core.Title{Key: k, Type: core.TypeMovie, IDs: core.IDs{TMDB: k.TMDB()}, Title: filmNames[n], Year: 2000 + n}
}

func filmRow(n int, id, group, hash string) core.Release {
	return core.Release{ID: id, IndexerID: "idx", Indexer: "Index", Name: fmt.Sprintf("%s.%d.1080p.WEB-DL.H264-%s", filmNames[n], 2000+n, group), Size: 2_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: hash}
}

// listed is an indexer that has these rows for each film.
type listed struct {
	rows  map[int64][]core.Release
	asked func() // while it is asked, if set
}

func (l *listed) Name() string { return "idx" }
func (l *listed) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, errors.New("no NZB")
}
func (l *listed) Search(_ context.Context, q core.SearchRequest) ([]core.Release, error) {
	if l.asked != nil {
		l.asked()
	}
	return slices.Clone(l.rows[q.IDs.TMDB]), nil
}

type oneFilm struct{ resolver.ConsoleCatalog }

func (oneFilm) Get(_ context.Context, k core.RatingKey) (*core.Title, error) { return filmAt(k), nil }

// blockedWorld keeps films 1 and 2 with a copy each, "own" at the indexer.
type blockedWorld struct {
	*repairWorld
	from *listed
}

func own(n int64) string { return showHash(core.MovieKey(n)) }

func newBlockedWorld(t *testing.T) *blockedWorld { return newBlockedWorldOf(t, true, nil) }

// newBlockedWorldOf is that, or of episodes 1 and 2 of a show, in one pack. rows are what
// the indexer has instead.
func newBlockedWorldOf(t *testing.T, films bool, rows map[int64][]core.Release) *blockedWorld {
	w := &blockedWorld{from: &listed{rows: map[int64][]core.Release{}}}
	w.repairWorld = &repairWorld{T: t, known: true, films: films, key: "test-key-123", a: &countedAccount{kind: config.DebridRealDebrid, seen: map[string]int{}, sent: map[string]int{}, at: time.UnixMilli(1_900_000_000_000)}}
	w.a.pack = !films
	w.db = store.OpenTest(t)
	for n := range int64(2) {
		w.from.rows[n+1] = []core.Release{filmRow(int(n+1), fmt.Sprint("own", n+1), "GRP", own(n+1))}
	}
	if rows != nil {
		w.from.rows = rows
	}
	w.serve()
	w.begin(1)
	return w
}

// serve starts the resolver, anew after the first time: nothing is in memory then but
// what it stored.
func (w *blockedWorld) serve() {
	if w.rules != nil {
		_ = w.rules.Close()
	}
	cfg := config.Defaults(w.TempDir())
	hd := cfg.Quality.Profiles[0]
	hd.Name = "HD"
	cfg.Quality.Profiles = append(cfg.Quality.Profiles, hd)
	w.rules = resolver.New(w.from, nil, w.db, cfg, resolver.Options{Now: w.a.now, BlocksChanged: func() { w.r.BlocksChanged(context.Background()) }})
	w.Cleanup(func() { _ = w.rules.Close() })
	if w.start != nil {
		w.start()
	}
}

// answered checks that n adds of the other copy are on record, each with its answer and the
// item that came of it: whoever clears the account later can tell whose it is.
func (w *blockedWorld) answered(n int) {
	w.Helper()
	all := w.count(`SELECT COUNT(*) FROM debrid_claims WHERE info_hash='` + otherHash + `'`)
	known := w.count(`SELECT COUNT(*) FROM debrid_claims WHERE info_hash='` + otherHash + `' AND state='acked' AND item_id<>''`)
	if all != n || known != n {
		w.Errorf("adds of the other copy on record: %d, answered: %d, want %d", all, known, n)
	}
}

// titleBlock blocks a release for film n, or lets it in, as the console does.
func (w *blockedWorld) titleBlock(n int, r core.Release, blocked bool) {
	w.Helper()
	w.blockAt(core.MovieKey(int64(n)), r, blocked)
}

func (w *blockedWorld) blockAt(key core.RatingKey, r core.Release, blocked bool) {
	w.Helper()
	body, _ := json.Marshal(map[string]any{"releaseId": r.ID, "name": r.Name, "blocked": blocked})
	got := httptest.NewRecorder()
	w.rules.ConsoleHandler(resolver.ConsoleDeps{Catalog: oneFilm{}}).ServeHTTP(got, httptest.NewRequest(http.MethodPut, "/title-blocks/"+key.String(), strings.NewReader(string(body))))
	if got.Code >= 300 {
		w.Fatalf("block: %d %s", got.Code, got.Body)
	}
}

func (w *blockedWorld) blockForAll(n int, r core.Release) {
	w.Helper()
	req := resolver.BlockRequest{ReleaseID: r.ID, Name: r.Name}
	if n != 0 {
		req.TitleKey = core.MovieKey(int64(n))
	}
	_, err := w.rules.Block(w.Context(), req, "no")
	check(w.T, err)
}

// copyOf is the torrent film n is bound to, how, and what the page says of it.
func (w *blockedWorld) copyOf(n int64) (hash, by, state string) {
	w.Helper()
	row := w.row(core.MovieKey(n))
	return row.Hold.ContentKey, string(row.BoundBy), row.State.String()
}

func (w *blockedWorld) row(key core.RatingKey) keep.TitleRow {
	w.Helper()
	p, err := (keep.Service{Store: w.st}).Title(w.Context(), keep.Principal{Owner: true}, key, keep.Evidence{Configured: w.creds()})
	check(w.T, err)
	return p.Keeps[0].Rows[0]
}

// pick has a person choose r for film 1.
func (w *blockedWorld) pick(r core.Release) {
	w.Helper()
	k, err := w.st.Find(w.Context(), core.MovieKey(1), keep.ScopeTitle, keep.AutoSlot)
	check(w.T, err)
	rows, err := w.rules.SearchForKeep(w.Context(), filmAt(core.MovieKey(1)), core.KeepAsker{Profile: "HD"})
	check(w.T, err)
	i := slices.IndexFunc(rows, func(row core.Release) bool { return row.InfoHash == r.InfoHash })
	if i < 0 {
		w.Fatalf("%s is not offered: %+v", r.ID, rows)
	}
	r = rows[i]
	target := ""
	if r.Target != nil {
		raw, _ := json.Marshal(r.Target)
		target = string(raw)
	}
	pick := keep.Pick{Version: 1, Target: target, Source: r.IndexerID, Release: r.ID, Content: r.InfoHash, Name: r.Name, Size: r.Size}
	_, err = w.st.AddJob(w.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobRetry, Batch: "pick" + r.ID, Reason: keep.ReasonPicked, ResumeRelease: pick.Encode()})
	check(w.T, err)
	w.st.Changed(w.Context())
}

func (w *blockedWorld) is(when string, n int64, hash, by, state string) {
	w.Helper()
	if h, b, s := w.copyOf(n); h != hash || b != by && by != "" || state != "" && s != state {
		w.Errorf("%s: film %d has %.4s by %s and is %s, want %.4s, %s, %s; sent %v; %s", when, n, h, b, s, hash, by, state, w.a.sent, w.left())
	}
}

const (
	otherHash = "0123456789012345678901234567890123456789"
	ready     = "ready"
)

// A block names what the release holds, whatever the server has in memory, whatever ID
// was blocked and for how many titles: the copy goes, and does not come back under another
// name. The searches come to an end.
func TestBlockNamesWhatItHolds(t *testing.T) {
	first := filmRow(1, "own1", "GRP", own(1))
	library := core.Release{ID: "vault-bt:" + own(1), Name: first.Name}
	for _, tc := range []struct {
		name  string
		block func(*blockedWorld)
	}{
		{"for the title", func(w *blockedWorld) { w.titleBlock(1, first, true) }},
		{"for the title, the library's row", func(w *blockedWorld) { w.titleBlock(1, library, true) }},
		{"for all, from the title", func(w *blockedWorld) { w.blockForAll(1, first) }},
		{"for all, of no title", func(w *blockedWorld) { w.blockForAll(0, first) }},
		{"for all, the library's row", func(w *blockedWorld) { w.blockForAll(1, library) }},
		{"for all, the library's row of no title", func(w *blockedWorld) { w.blockForAll(0, library) }},
		{"from before, its ID and name alone", func(w *blockedWorld) {
			_, err := w.db.ExecContext(w.Context(), `INSERT INTO resolver_title_blocks(rating_key,release_id,name) VALUES(?,?,?)`, int64(core.MovieKey(1)), "own1", first.Name)
			check(w.T, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newBlockedWorld(t)
			w.turns(time.Hour)
			w.serve()
			tc.block(w)
			w.serve()
			// The same torrent under another name, still on the account.
			w.from.rows[1] = []core.Release{filmRow(1, "again", "OTHER", own(1))}
			w.searches = 0
			w.turns(3 * time.Hour)
			if _, _, state := w.copyOf(1); state == ready {
				t.Errorf("the blocked copy is Ready; %s", w.left())
			}
			if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE keep_id=1`); n != 2 || w.searches > 2 {
				t.Errorf("%d jobs and %d searches in three hours", n, w.searches)
			}
			w.from.rows[1] = append(w.from.rows[1], filmRow(1, "other", "NEW", otherHash))
			w.turns(48 * time.Hour)
			w.is("there is another", 1, otherHash, "", ready)
			w.is("beside it", 2, own(2), "", ready)
		})
	}
}

func packRow(id, name string) core.Release {
	return core.Release{ID: id, IndexerID: "idx", Indexer: "Index", Name: name, Size: 4_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: own(1)}
}

// A block of one episode of a pack is of that episode, wherever the pack comes from; one
// of the whole pack is of all.
func TestBlockOfAnEpisodeOfAPack(t *testing.T) {
	first, second := core.EpisodeKey(1, 1, 1), core.EpisodeKey(1, 1, 2)
	library := "vault-bt:" + own(1)
	for _, tc := range []struct {
		name  string
		id    string // "" is the episode's own
		title core.RatingKey
		both  bool
	}{
		{"for all, from the title", "", first, false},
		{"for all, of no title", "", 0, false},
		{"the library's, played", core.TargetReleaseID(library, core.ReleaseTarget{Season: 1, Episode: 1}), first, false},
		{"the library's, of no title", core.TargetReleaseID(library, core.ReleaseTarget{Season: 1, Episode: 1}), 0, false},
		{"the whole pack", library, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pack := []core.Release{packRow("pack", "Show.S01.1080p.WEB-DL.H264-GRP")}
			w := newBlockedWorldOf(t, false, map[int64][]core.Release{0: pack, 1: pack})
			w.turns(time.Hour)
			w.serve()
			id := tc.id
			if id == "" {
				id = w.row(first).ReleaseID
			}
			_, err := w.rules.Block(t.Context(), resolver.BlockRequest{ReleaseID: id, Name: "Show.S01.1080p.WEB-DL.H264-GRP", TitleKey: tc.title}, "no")
			check(t, err)
			w.serve()
			again := []core.Release{packRow("again", "Show.S01.1080p.WEB-DL.H264-OTHER")}
			w.from.rows = map[int64][]core.Release{0: again, 1: again}
			w.searches = 0
			w.turns(3 * time.Hour)
			if state := w.row(first).State.String(); state == ready || w.searches > 4 {
				t.Errorf("the blocked episode is %s after %d searches; %s", state, w.searches, w.left())
			}
			if state := w.row(second).State.String(); (state == ready) == tc.both {
				t.Errorf("the other episode is %s; %s", state, w.left())
			}
		})
	}
}

// A block is about one post that nobody has read. Neither the title's torrent of the same name
// nor another post of that name is what it says.
func TestBlockOfAnUnreadPost(t *testing.T) {
	for _, all := range []bool{false, true} {
		t.Run(fmt.Sprint("for all titles ", all), func(t *testing.T) { blockOfAnUnreadPost(t, all) })
	}
}

func blockOfAnUnreadPost(t *testing.T, all bool) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	post := filmRow(1, "post", "GRP", "")
	post.Protocol = core.ProtocolUsenet
	w.from.rows[1] = append(w.from.rows[1], post, filmRow(1, "other", "NEW", otherHash))
	if all {
		w.blockForAll(1, post)
	} else {
		w.titleBlock(1, post, true)
	}
	repost := post
	repost.ID, repost.IndexerID = "repost", "idx2"
	if w.rules.KeptRefused(core.MovieKey(1), repost, time.Time{}) || !w.rules.KeptRefused(core.MovieKey(1), post, time.Time{}) {
		t.Error("another post of the name is refused, or the blocked one is not")
	}
	w.turns(3 * time.Hour)
	w.is("the post is blocked", 1, own(1), "match", ready)
	if len(w.a.sent) != 0 {
		t.Errorf("sent %v", w.a.sent)
	}
}

// A block goes by the title's key. When two episodes of one torrent change places, the one
// that is at the key now has a refused copy, and the one that went has its own back.
func TestBlockAfterARenumbering(t *testing.T) {
	first, second := core.EpisodeKey(1, 1, 1), core.EpisodeKey(1, 1, 2)
	pack := []core.Release{packRow("pack", "Show.S01.1080p.WEB-DL.H264-GRP")}
	w := newBlockedWorldOf(t, false, map[int64][]core.Release{0: pack, 1: pack})
	ids := []int64{11, 12}
	episodes := func() map[core.RatingKey]keep.Story {
		out := map[core.RatingKey]keep.Story{}
		for i, id := range ids {
			out[core.EpisodeKey(1, 1, i+1)] = keep.Story{By: core.MetadataTMDB, ID: id, Season: 1, Episode: i + 1}
		}
		return out
	}
	w.r.Catalogue = &keep.Catalogue{
		Stories: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]keep.CatalogueStory, error) {
			out := map[core.RatingKey]keep.CatalogueStory{}
			for key, story := range episodes() {
				if slices.Contains(keys, key) {
					out[key] = keep.CatalogueStory{Show: core.ShowKey(1), Story: story}
				}
			}
			return out, nil
		},
		Show: func(context.Context, core.RatingKey) (keep.Layout, error) {
			return keep.Layout{By: core.MetadataTMDB, Episodes: episodes(), Whole: map[int]bool{1: true}, Keyed: true}, nil
		},
	}
	w.turn = runner.Term(w.r, "node")
	w.turns(time.Hour)
	one, two := w.row(first).KeepID, w.row(second).KeepID
	w.blockAt(first, core.Release{ID: "vault-bt:" + own(1), Name: "Show"}, true)
	w.turns(time.Hour)
	look := func(when string, refused, fine int64) {
		t.Helper()
		if a, b := w.row(first), w.row(second); a.KeepID != refused || a.State.String() == ready || b.KeepID != fine || b.State.String() != ready {
			t.Errorf("%s: %d is %s, and %d is %s; %s", when, a.KeepID, a.State, b.KeepID, b.State, w.left())
		}
	}
	look("blocked", one, two)
	ids[0], ids[1] = ids[1], ids[0]
	w.turns(27 * time.Hour)
	look("they have changed places", two, one)
}

// Whoever blocked a torrent for all titles gets it for none, under no other ID.
func TestBlockForAllIsForOtherTitles(t *testing.T) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	_, err := w.rules.SearchReleases(t.Context(), filmAt(core.MovieKey(1)), resolver.SearchOptions{Profile: "HD"}) // somebody looked at its list
	check(t, err)
	w.serve()
	if w.count(`SELECT COUNT(*) FROM resolver_release_set WHERE member='own1'`) != 1 {
		t.Fatal("the list was not stored")
	}
	w.blockForAll(0, core.Release{ID: "own1"})
	w.serve()
	w.titleBlock(2, filmRow(2, "own2", "GRP", own(2)), true)
	w.from.rows[2] = []core.Release{filmRow(2, "twin", "OTHER", own(1))}
	w.turns(3 * time.Hour)
	if h, _, state := w.copyOf(2); h != own(2) || state == ready {
		t.Errorf("film 2 has %.4s and is %s; %s", h, state, w.left())
	}
	w.from.rows[2] = append(w.from.rows[2], filmRow(2, "other", "NEW", otherHash))
	w.turns(30 * time.Hour)
	w.is("there is another", 2, otherHash, "", ready)
}

// The name of an NZB says no number, and the block is of the library's own row, or of
// another post with the same articles: it is not a pack for that.
func TestBlockOfANumberlessNZB(t *testing.T) {
	const content = "nzb:1111111111111111111111111111111111111111111111111111111111111111"
	pack := []core.Release{packRow("pack", "Show.S01.1080p.WEB-DL.H264-GRP")}
	w := newBlockedWorldOf(t, false, map[int64][]core.Release{0: pack, 1: pack})
	for _, q := range []string{
		`INSERT INTO keep_holds(release_id,protocol,content_key,vault_key,name,size,created_at,verified_at) SELECT 'post','usenet','` + content + `','` + content + `','a1b2c3d4e5f6a7b8',4000000000,created_at,verified_at FROM keep_holds LIMIT 1`,
		`UPDATE keep_bindings SET hold_id=(SELECT id FROM keep_holds WHERE protocol='usenet'),release_id='post',release_name='',named_hold=0 WHERE keep_id=1`,
	} {
		_, err := w.db.ExecContext(t.Context(), q)
		check(t, err)
	}
	judged := func() bool {
		w.Helper()
		_, _, err := w.st.CompareRefused(t.Context(), 0)
		check(t, err)
		return w.count(`SELECT COUNT(*) FROM keep_losses WHERE keep_id=1 AND cause='refused' AND ended IS NULL`) == 1
	}
	if judged() {
		t.Fatal("refused before anybody blocked it")
	}
	_, err := w.rules.Block(t.Context(), resolver.BlockRequest{ReleaseID: "vault-" + content}, "no")
	check(t, err)
	if !judged() {
		t.Error("the library's row was blocked")
	}
	_, err = w.rules.Unblock(t.Context(), "vault-"+content)
	check(t, err)
	if judged() {
		t.Error("the block is gone")
	}
	_, err = w.db.ExecContext(t.Context(), `INSERT INTO resolver_content_links(release_id,content_id,prefetch_id,updated_at) VALUES('twin','`+content+`','',?)`, w.a.now().Unix())
	check(t, err)
	_, err = w.rules.Block(t.Context(), resolver.BlockRequest{ReleaseID: "twin"}, "no")
	check(t, err)
	if !judged() {
		t.Error("a post with the same articles was blocked")
	}
}

// What is on its way when the block of the copy is lifted does not take its place: the
// title has the copy that it had, a picked one picked. The add is counted, and its item
// stays.
func TestBlockIsLiftedMeanwhile(t *testing.T) {
	for _, picked := range []bool{false, true} {
		for _, when := range []string{"downloading", "waiting", "given up"} {
			t.Run(fmt.Sprintf("picked %v, %s", picked, when), func(t *testing.T) {
				w := newBlockedWorld(t)
				w.turns(time.Hour)
				by := "match"
				if picked {
					by = "pick"
					w.pick(filmRow(1, "own1", "GRP", own(1)))
					w.turns(time.Hour)
				}
				w.is("before", 1, own(1), by, ready)
				w.a.advance(time.Hour)
				first := filmRow(1, "own1", "GRP", own(1))
				w.titleBlock(1, first, true)
				if when == "downloading" {
					w.a.slow = 1000 + len(w.a.rows)
					w.from.rows[1] = append(w.from.rows[1], filmRow(1, "other", "NEW", otherHash))
				}
				if when == "given up" {
					w.a.dead = map[string]bool{}
					for i := range 12 {
						h := fmt.Sprintf("%040x", 5000+i)
						w.a.dead[h] = true
						w.from.rows[1] = append(w.from.rows[1], filmRow(1, fmt.Sprint("dead", i), "NEW", h))
					}
					w.turns(6 * time.Hour)
				}
				w.turns(time.Hour)
				if row := w.row(core.MovieKey(1)); (row.Warning == "nothing-added") != (when == "given up") || (row.Active == nil) != (when == "given up") {
					t.Fatalf("%s, warns of %q, job %+v", row.State, row.Warning, row.Active)
				}
				if w.a.sent[otherHash] != map[string]int{"downloading": 1}[when] {
					t.Fatalf("sent %v; %s", w.a.sent, w.left())
				}
				w.titleBlock(1, first, false)
				w.turns(5 * time.Minute)
				w.is("lifted", 1, own(1), by, ready)
				if row := w.row(core.MovieKey(1)); row.Warning != "" || row.Active != nil {
					t.Errorf("lifted: warns of %q, job %+v", row.Warning, row.Active)
				}
				w.a.slow = 0
				w.turns(30 * time.Hour)
				w.is("a day later", 1, own(1), by, ready)
				if row := w.row(core.MovieKey(1)); row.Warning != "" || row.Active != nil {
					t.Errorf("warns of %q, job %+v", row.Warning, row.Active)
				}
				if n := w.count(`SELECT COUNT(*) FROM keep_dispatches`); n != 0 {
					t.Errorf("%d adds are open", n)
				}
				w.answered(map[string]int{"downloading": 1}[when])
				// The next block begins anew.
				w.titleBlock(1, first, true)
				w.from.rows[1] = []core.Release{first, filmRow(1, "third", "NEWER", strings.Repeat("3", 40))}
				w.turns(time.Hour)
				if h, _, s := w.copyOf(1); h == own(1) || s != ready {
					t.Errorf("blocked again: %.4s, %s; %s", h, s, w.left())
				}
			})
		}
	}
}

// The blocks come first in a turn: neither what it settles nor any job, a season's
// included, meets a loss whose block is gone.
func TestBlocksComeFirstInATurn(t *testing.T) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	open := func() int { return w.count(`SELECT COUNT(*) FROM keep_losses WHERE ended IS NULL`) }
	begin, met := w.r.Reconcile.Evidence, -1
	w.r.Reconcile.Evidence = func() func(context.Context, keep.Dispatch) (keep.Settlement, error) {
		met = open()
		return begin()
	}
	for _, blocked := range []bool{true, false} {
		w.titleBlock(1, filmRow(1, "own1", "GRP", own(1)), blocked)
		w.turns(5 * time.Minute)
		if want := map[bool]int{true: 1}[blocked]; met != want || open() != want {
			t.Errorf("blocked %v: the turn met %d open losses and left %d, want %d", blocked, met, open(), want)
		}
	}
}

// Somebody blocks the copy by mistake and undoes it: it stays, also when the work for
// another one is about to be done in the same moment.
func TestBlockIsTakenBackSoon(t *testing.T) {
	first, other := filmRow(1, "own1", "GRP", own(1)), filmRow(1, "other", "NEW", otherHash)
	for _, when := range []string{"while it is searched for", "when the other one has arrived"} {
		for _, picked := range []bool{false, true} {
			w := newBlockedWorld(t)
			w.turns(time.Hour)
			by := "match"
			if picked {
				by = "pick"
				w.pick(first)
				w.turns(time.Hour)
			}
			w.a.advance(time.Hour)
			w.from.rows[1] = []core.Release{other}
			if when == "while it is searched for" {
				w.from.asked = func() {
					w.from.asked = nil
					w.titleBlock(1, first, false)
				}
				w.titleBlock(1, first, true)
				w.turns(time.Hour)
			} else {
				w.a.slow = 1000 + len(w.a.rows)
				w.titleBlock(1, first, true)
				w.turns(time.Hour)
				w.a.slow = 0
				w.a.advance(time.Hour)
				w.titleBlock(1, first, false)
				w.turns(time.Hour)
			}
			if w.a.sent[otherHash] != 1 { // for nothing
				t.Fatalf("%s: sent %v; %s", when, w.a.sent, w.left())
			}
			w.is(fmt.Sprintf("%s, picked %v", when, picked), 1, own(1), by, ready)
			w.turns(30 * time.Hour)
			w.is("a day later", 1, own(1), by, ready)
		}
	}
}

// The block is gone, and the leader has not written that yet, when another copy arrives: the
// title keeps the one it has. What a person picked meanwhile takes its place.
func TestBlockIsGoneAndNotWrittenYet(t *testing.T) {
	first, other := filmRow(1, "own1", "GRP", own(1)), filmRow(1, "other", "NEW", otherHash)
	for _, picks := range []bool{false, true} {
		w := newBlockedWorld(t)
		w.turns(time.Hour)
		w.from.rows[1] = append(w.from.rows[1], other)
		w.a.slow = 1000 + len(w.a.rows)
		if !picks {
			w.titleBlock(1, first, true)
		} else {
			w.pick(other)
			w.turns(5 * time.Minute)
			w.titleBlock(1, first, true)
		}
		w.turns(time.Hour)
		if w.a.sent[otherHash] != 1 || w.count(`SELECT COUNT(*) FROM keep_losses WHERE ended IS NULL AND cause='refused'`) != 1 {
			t.Fatalf("sent %v; %s", w.a.sent, w.left())
		}
		w.older = true // nothing is compared
		w.titleBlock(1, first, false)
		w.a.slow = 0
		w.turns(3 * time.Hour)
		want, by := own(1), "match"
		if picks {
			want, by = otherHash, "pick"
		}
		w.is(fmt.Sprintf("picks %v", picks), 1, want, by, "")
		w.older = false
		w.turns(3 * time.Hour)
		w.is(fmt.Sprintf("picks %v, compared", picks), 1, want, by, ready)
		if n := w.count(`SELECT COUNT(*) FROM keep_dispatches`) + w.count(`SELECT COUNT(*) FROM keep_jobs WHERE status IN ('queued','running','waiting')`); n != 0 {
			t.Errorf("picks %v: %d jobs and adds are open; %s", picks, n, w.left())
		}
		w.answered(1)
	}
}

// A picked copy that was blocked before it was picked is put back when its account loses
// it: the pick is the later word.
func TestPickedAfterTheBlockIsPutBack(t *testing.T) {
	w := newBlockedWorld(t)
	first := filmRow(1, "own1", "GRP", own(1))
	w.turns(time.Hour)
	w.titleBlock(1, first, true)
	w.a.advance(time.Hour)
	_, err := w.db.ExecContext(t.Context(), `UPDATE keep_bindings SET bound_by='pick',chosen_hold=hold_id,chosen_at=? WHERE keep_id=1`, w.a.now().UnixMilli())
	check(t, err)
	w.turns(time.Hour)
	w.is("picked after the block", 1, own(1), "pick", ready)
	w.a.remove(own(1))
	w.turns(30 * time.Hour)
	if w.a.sent[own(1)] != 1 {
		t.Errorf("put back %d times; %s", w.a.sent[own(1)], w.left())
	}
	w.is("put back", 1, own(1), "pick", ready)
}

// The release that is on its way is blocked before it is there: it is not bound, and the
// job goes on with the next. So it is for the first copy of a title too.
func TestBlockOfWhatIsOnItsWay(t *testing.T) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	third := strings.Repeat("3", 40)
	w.a.advance(time.Hour)
	w.titleBlock(1, filmRow(1, "own1", "GRP", own(1)), true)
	w.a.slow = 1000 + len(w.a.rows)
	other := filmRow(1, "other", "NEW", otherHash)
	w.from.rows[1] = append(w.from.rows[1], other)
	w.turns(time.Hour)
	if w.a.sent[otherHash] != 1 {
		t.Fatalf("sent %v; %s", w.a.sent, w.left())
	}
	w.titleBlock(1, other, true)
	w.from.rows[1] = append(w.from.rows[1], filmRow(1, "third", "NEWER", third))
	w.a.slow = 0
	w.turns(12 * time.Hour)
	w.is("blocked while it came", 1, third, "", ready)
	if w.a.sent[otherHash] != 1 {
		t.Errorf("sent %v", w.a.sent)
	}
}

// The word of a person on a copy is from when they picked it, not from when it was there.
func TestBlockAfterThePick(t *testing.T) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	other := filmRow(1, "other", "NEW", otherHash)
	w.from.rows[1] = append(w.from.rows[1], other)
	w.a.slow = 1000 + len(w.a.rows)
	w.pick(other)
	w.turns(time.Hour)
	if w.a.sent[otherHash] != 1 {
		t.Fatalf("sent %v; %s", w.a.sent, w.left())
	}
	w.titleBlock(1, other, true)
	w.turns(time.Hour)
	w.a.slow = 0
	w.turns(12 * time.Hour)
	w.is("the pick was blocked after it was made", 1, own(1), "match", ready)
}

// A pick that is blocked before it is sent is not sent, and says why.
func TestPickBlockedBeforeItIsSent(t *testing.T) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	other := filmRow(1, "other", "NEW", otherHash)
	w.from.rows[1] = append(w.from.rows[1], other)
	w.pick(other)
	w.a.advance(time.Minute)
	w.titleBlock(1, other, true)
	w.turns(time.Hour)
	w.is("the pick was blocked", 1, own(1), "match", ready)
	js, err := w.st.Jobs(t.Context(), 1)
	check(t, err)
	said := ""
	for _, j := range js {
		if j.Reason == keep.ReasonPicked && len(j.Attempts) > 0 {
			said = j.Attempts[len(j.Attempts)-1].Outcome
		}
	}
	if said != "refused" || w.a.sent[otherHash] != 0 {
		t.Errorf("it says %q; sent %v; %s", said, w.a.sent, w.left())
	}
}

// What a person picks while the copy is blocked is theirs, whatever becomes of the block.
func TestPickWhileTheCopyIsBlocked(t *testing.T) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	first, other := filmRow(1, "own1", "GRP", own(1)), filmRow(1, "other", "NEW", otherHash)
	w.titleBlock(1, first, true)
	w.turns(time.Hour)
	w.from.rows[1] = append(w.from.rows[1], other)
	w.a.slow = 1000 + len(w.a.rows)
	js, err := w.st.Jobs(t.Context(), 1)
	check(t, err)
	for _, j := range js { // the search that waits gives way to the pick
		if j.Status == keep.JobParked {
			_, err := w.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled' WHERE id=?`, j.ID)
			check(t, err)
		}
	}
	w.pick(other)
	w.turns(time.Hour)
	w.titleBlock(1, first, false)
	w.turns(10 * time.Minute)
	w.a.slow = 0
	w.turns(12 * time.Hour)
	w.is("picked", 1, otherHash, "pick", ready)
}

// A block from before that knows only a name does not keep a person from picking the same
// torrent under another one: that is the later word, and the loss is over.
func TestPickOfTheBlockedCopy(t *testing.T) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	first := filmRow(1, "own1", "GRP", own(1))
	_, err := w.db.ExecContext(t.Context(), `INSERT INTO resolver_title_blocks(rating_key,release_id,name) VALUES(?,?,?)`, int64(core.MovieKey(1)), "own1", first.Name)
	check(t, err)
	w.from.rows[1] = nil
	w.serve()
	w.turns(time.Hour)
	if _, _, state := w.copyOf(1); state == ready {
		t.Fatal("it is not refused")
	}
	again := filmRow(1, "again", "OTHER", own(1))
	w.from.rows[1] = []core.Release{again}
	w.serve()
	_, err = w.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='cancelled' WHERE keep_id=1 AND status='waiting'`)
	check(t, err)
	w.pick(again)
	w.turns(time.Hour)
	w.is("picked again", 1, own(1), "pick", ready)
	w.r.BlocksChanged(t.Context())
	w.turns(time.Hour)
	w.is("compared again", 1, own(1), "pick", ready)
}

// The release of a strict pin is blocked for all titles, from another one: the pin keeps
// nothing else from its title.
func TestBlockOfAPinnedRelease(t *testing.T) {
	w := newBlockedWorld(t)
	w.turns(time.Hour)
	first := filmRow(1, "own1", "GRP", own(1))
	_, err := w.rules.Pin(t.Context(), core.MovieKey(1), "Signal", first, "")
	check(t, err)
	w.turns(time.Hour)
	w.is("pinned", 1, own(1), "", ready)
	w.from.rows[1] = append(w.from.rows[1], filmRow(1, "other", "NEW", otherHash))
	w.blockForAll(2, first)
	w.turns(12 * time.Hour)
	w.is("blocked for all", 1, otherHash, "", "")
}

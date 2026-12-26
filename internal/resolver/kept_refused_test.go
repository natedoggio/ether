package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Every kind of mark there is against the copy a title is kept with: only what a person
// blocked costs it. What is refused is not taken again either, whatever row lists it. All
// of it is the same after a restart.
func TestOnlyAPersonRefusesACopy(t *testing.T) {
	const name, packName, post = "The.Signal.1999.1080p.WEB-DL.H264-GRP", "Boundary.Bay.S01.1080p.WEB-DL.H264-GRP", "The.Signal.1999.1080p.BluRay.H264-GRP"
	hash, packHash, articles := strings.Repeat("ab", 20), strings.Repeat("cd", 20), "nzb:"+strings.Repeat("e", 64)
	film, episode := matrixTitle(), episodeTitle()
	target := core.ReleaseTarget{Season: 1, Episode: 3}
	now := time.UnixMilli(1_900_000_000_000)

	copyOf := func(id, name, hash string) core.Release {
		return core.Release{ID: id, Name: name, Protocol: core.ProtocolTorrent, InfoHash: hash}
	}
	pack := copyOf("pack", packName, packHash)
	inPack := pack
	inPack.ID, inPack.Target = core.TargetReleaseID("pack", target), &core.ReleaseTarget{Season: 1, Episode: 3}
	listed := inPack // as a search lists it
	listed.Target = &core.ReleaseTarget{PackID: "pack", Season: 1, Episode: 3}
	nzb := core.Release{ID: "post", Name: post, Protocol: core.ProtocolUsenet, ContentID: articles}
	unread := core.Release{ID: "post", Name: post, Protocol: core.ProtocolUsenet} // nobody knows what it holds
	// Its name has no number, which Keep takes for a pack.
	unnamed := core.Release{ID: "unnamed", Name: "a1b2c3d4", Protocol: core.ProtocolUsenet, ContentID: "nzb:" + strings.Repeat("f", 64), Target: &core.ReleaseTarget{Season: 1, Episode: 3}}
	// Its target says whose it is, and names no episode.
	brought := copyOf("brought", "Another.Pack.S01", packHash)
	brought.Target = &core.ReleaseTarget{ReportedIDs: core.IDs{TMDB: 2}}
	copies := []struct {
		name  string
		title *core.Title
		rel   core.Release
	}{
		{"own", film, copyOf("own", name, hash)},
		{"the torrent, from another source", film, copyOf("other", "Another.Name", hash)},
		{"the name, another torrent", film, copyOf("third", name, strings.Repeat("9", 40))},
		{"own, for another title", episode, copyOf("own", name, hash)},
		{"the torrent, for another title", episode, copyOf("other", "Another.Name", hash)},
		{"an episode of the pack", episode, inPack},
		{"the pack, for another title", film, copyOf("pack", packName, packHash)},
		{"the NZB", film, nzb},
		{"its articles, from another source", film, core.Release{ID: "again", Name: "Another.Post", Protocol: core.ProtocolUsenet, ContentID: articles}},
		{"its articles, for another title", episode, core.Release{ID: "again", Name: "Another.Post", Protocol: core.ProtocolUsenet, ContentID: articles}},
		{"an NZB without a number", episode, unnamed},
		{"the pack, as a feed brings it", episode, brought},
		{"another post with the name of the NZB", film, core.Release{ID: "repost", IndexerID: "idx2", Name: post, Protocol: core.ProtocolUsenet}},
		{"a torrent with the name of the NZB", film, copyOf("named", post, strings.Repeat("7", 40))},
	}
	block := func(title *core.Title, r core.Release) func(context.Context, *Service) error {
		return func(ctx context.Context, s *Service) error {
			s.rememberReleases(title, []core.Release{r})
			return s.setTitleBlock(ctx, title, r.ID, r.Name, true, nil)
		}
	}
	everywhere := func(title *core.Title, r core.Release) func(context.Context, *Service) error {
		return func(ctx context.Context, s *Service) error {
			s.rememberReleases(title, []core.Release{r})
			_, err := s.Block(ctx, BlockRequest{ReleaseID: r.ID, TitleKey: title.Key, Name: r.Name}, "no")
			return err
		}
	}
	unknown := func(id string) func(context.Context, *Service) error { // of nothing but its ID, as from the Cache page
		return func(ctx context.Context, s *Service) error {
			_, err := s.Block(ctx, BlockRequest{ReleaseID: id}, "no")
			return err
		}
	}
	old := func(id, name string) func(context.Context, *Service) error {
		return func(ctx context.Context, s *Service) error {
			_, err := s.db.ExecContext(ctx, `INSERT INTO resolver_title_blocks(rating_key,release_id,name) VALUES(?,?,?)`, int64(film.Key), id, name)
			s.loadTitleBlocks(ctx)
			return err
		}
	}
	for _, tc := range []struct {
		name string
		mark func(context.Context, *Service) error
		want string // of the copies, in their order
	}{
		{"none", func(context.Context, *Service) error { return nil }, ".............."},
		{"blocked for the title", block(film, copies[0].rel), "xx............"},
		{"the library's row blocked for the title", block(film, core.Release{ID: "vault-bt:" + hash, Name: name}), "xx............"},
		{"the pack blocked, in the row of the episode", block(episode, listed), ".....x.....x.."},
		{"the pack blocked, by its own ID", block(episode, pack), ".....x.....x.."},
		{"the NZB blocked for the title", block(film, nzb), ".......xx....."},
		{"the NZB, which nobody has read, blocked for the title", block(film, unread), ".......x......"},
		{"it blocked for all titles", everywhere(film, unread), ".......x......"},
		{"it from before", old("gone", post), ".......x....xx"},
		{"it from before, with its ID", old("post", "Older.Name"), ".......x......"},
		{"it from before, and blocked again", func(ctx context.Context, s *Service) error {
			if err := old("post", post)(ctx, s); err != nil {
				return err
			}
			return block(film, unread)(ctx, s)
		}, ".......x......"},
		{"a torrent without a hash blocked for the title", block(film, core.Release{ID: "bare", Name: name, Protocol: core.ProtocolTorrent}), ".............."},
		{"blocked for all titles", everywhere(film, copies[0].rel), "xx.xx........."},
		{"the library's row blocked for all titles", everywhere(film, core.Release{ID: "vault-bt:" + hash, Name: name}), "xx.xx........."},
		{"the NZB blocked for all titles", everywhere(film, nzb), ".......xxx...."},
		{"the pack blocked for all titles, for the episode", everywhere(episode, listed), ".....x.....x.."},
		{"the pack itself blocked for all titles", everywhere(episode, pack), ".....xx....x.."},
		{"the library's row, and nothing in memory", unknown("vault-bt:" + hash), "xx.xx........."},
		{"the library's row of the episode, the same", unknown(core.TargetReleaseID("vault-bt:"+packHash, target)), ".....x.....x.."},
		{"the library's row of the pack, the same", unknown("vault-bt:" + packHash), ".....xx....x.."},
		{"the library's row of the NZB, the same", unknown("vault-" + articles), ".......xxx...."},
		{"the library's row of the one without a number, the same", unknown("vault-" + unnamed.ContentID), "..........x..."},
		{"another post of the one without a number", func(ctx context.Context, s *Service) error {
			whole := core.Release{ID: "elsewhere", Name: "Other", Protocol: core.ProtocolUsenet, ContentID: unnamed.ContentID}
			return everywhere(film, whole)(ctx, s)
		}, "..........x..."},
		{"from before, nobody knows what it held", old("lost", name), "x.x..........."},
		{"from before, with its ID", old("own", "Older.Name"), "x............."},
		{"from before, and what it held is known", func(ctx context.Context, s *Service) error {
			_, err := s.db.ExecContext(ctx, `INSERT INTO resolver_title_blocks(rating_key,release_id,name,content_key) VALUES(?,'lost',?,?)`, int64(film.Key), name, "bt:"+hash)
			s.loadTitleBlocks(ctx)
			return err
		}, "xx............"},
		{"from before, the library's row for all titles", func(ctx context.Context, s *Service) error {
			_, err := s.db.ExecContext(ctx, `INSERT INTO resolver_bad(release_id,reason,created_at,manual) VALUES(?,'no',1,1)`, "vault-bt:"+hash)
			s.reloadBad(ctx, "vault-bt:"+hash)
			return err
		}, "xx.xx........."},
		{"marked as bad by itself", func(ctx context.Context, s *Service) error {
			for _, c := range copies {
				s.rememberReleases(c.title, []core.Release{c.rel}) // what they hold is known
				if err := s.MarkBad(ctx, c.rel.ID, "broken"); err != nil {
					return err
				}
			}
			return nil
		}, ".............."},
		{"cannot be read", func(ctx context.Context, s *Service) error { return s.MarkUnreadable(ctx, nzb, nil, "broken") }, ".............."},
		{"the wrong length", func(ctx context.Context, s *Service) error {
			r := copies[0].rel
			r.RuntimeRejection = "too short"
			return s.RejectRelease(ctx, film.Key, r)
		}, ".............."},
		{"could not be got", func(ctx context.Context, s *Service) error {
			s.noteFailedGrab(ctx, []string{articles, unnamed.ContentID, "own", "post"}, "gone")
			s.usenetVerdicts.RecordPlaybackFailure(now, "url", "", articles, "gone", true)
			return nil
		}, ".............."},
		{"a viewer chose another", func(ctx context.Context, s *Service) error {
			return s.RecordViewerChoice(ctx, 7, film, "third", copies[2].rel, nil)
		}, ".............."},
		{"another one pinned", func(ctx context.Context, s *Service) error {
			_, err := s.PinWithFallback(ctx, film.Key, film.Title, copies[2].rel, "", true)
			return err
		}, ".............."},
		{"rejected for the title, by nobody's block", func(ctx context.Context, s *Service) error { return s.RejectRelease(ctx, film.Key, copies[0].rel) }, ".............."},
		{"blocked and let in again", func(ctx context.Context, s *Service) error {
			if err := everywhere(film, copies[0].rel)(ctx, s); err != nil {
				return err
			}
			_, err := s.Unblock(ctx, "own")
			return err
		}, ".............."},
		{"blocked for the title and let in again", func(ctx context.Context, s *Service) error {
			if err := block(film, copies[0].rel)(ctx, s); err != nil {
				return err
			}
			return s.setTitleBlock(ctx, film, "own", name, false, nil)
		}, ".............."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := store.OpenTest(t)
			open := func() *Service {
				s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: func() time.Time { return now }})
				t.Cleanup(func() { _ = s.Close() })
				return s
			}
			s := open()
			if err := tc.mark(ctx, s); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"at once", "after a restart"} {
				if when != "at once" {
					s = open()
				}
				got := ""
				for _, c := range copies {
					mark := "."
					if s.KeptRefused(c.title.Key, c.rel, time.Time{}) {
						if mark = "x"; s.KeepBars(c.title.Key, c.rel) {
							t.Errorf("%s, %s: a person's block is told as something else", when, c.name)
						}
					}
					got += mark
				}
				if got != tc.want {
					t.Errorf("%s: %s, want %s", when, got, tc.want)
				}
			}
		})
	}
}

// A pack of which nobody knew what it holds when it was blocked is known by its ID alone, and
// so is one episode of it. What a search makes of it for an episode, and what is kept or was
// tried and has the episode's ID alone, are refused by both.
func TestBlockOfAPackByItsID(t *testing.T) {
	title, next := episodeTitle(), episodeTitle()
	next.Key, next.Episode = core.EpisodeKey(title.Key.TMDB(), 1, 4), 4
	id := func(episode int) string {
		return core.TargetReleaseID("pack", core.ReleaseTarget{Season: 1, Episode: episode})
	}
	const name = "Boundary.Bay.S01.1080p.WEB-DL.H264-GRP"
	for _, protocol := range []string{core.ProtocolUsenet, core.ProtocolTorrent} {
		now := core.Release{ID: "pack", IndexerID: "idx", Name: name, Protocol: protocol, Size: 20e9, Info: core.ReleaseInfo{Title: "Boundary Bay", Seasons: []int{1}, FullSeason: true, Height: 1080}}
		if protocol == core.ProtocolTorrent {
			now.InfoHash = strings.Repeat("cd", 20) // the source says it by now
		}
		for _, blocked := range []string{"pack", id(3), ""} {
			for _, all := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%.4s/all_%v", protocol, blocked, all), func(t *testing.T) {
					ctx := t.Context()
					db := store.OpenTest(t)
					open := func() *Service {
						s := New(&keepIndex{t: t, fakeIndexer: &fakeIndexer{releases: []core.Release{now}}}, nil, db, testCfg(), Options{KeepUsenet: func() bool { return true }, KeepMayFetch: func(core.Release) bool { return true }})
						t.Cleanup(func() { _ = s.Close() })
						return s
					}
					s := open()
					var err error
					switch {
					case blocked == "":
					case all:
						_, err = s.Block(ctx, BlockRequest{ReleaseID: blocked, Name: name, TitleKey: title.Key}, "no")
					default:
						err = s.setTitleBlock(ctx, title, blocked, name, true, nil)
					}
					if err != nil {
						t.Fatal(err)
					}
					for _, when := range []string{"at once", "after a restart"} {
						if when != "at once" {
							s = open()
						}
						for _, of := range []*core.Title{title, next} {
							want := blocked == "pack" && (all || of == title) || blocked == id(3) && of == title
							listed := now
							listed.ID, listed.Target = id(of.Episode), &core.ReleaseTarget{PackID: "pack", Season: 1, Episode: of.Episode}
							kept := core.Release{ID: listed.ID, Protocol: protocol, InfoHash: now.InfoHash, Target: &core.ReleaseTarget{Season: 1, Episode: of.Episode}}
							bare := kept
							bare.Target = nil
							for as, r := range map[string]core.Release{"listed": listed, "kept": kept, "by its ID": bare, "the pack": now} {
								if got := s.KeptRefused(of.Key, r, time.Time{}); got != want {
									t.Errorf("%s, episode %d, %s: refused %v, want %v", when, of.Episode, as, got, want)
								}
							}
							if rows, err := s.SearchForKeep(ctx, of, core.KeepAsker{Profile: "1080p"}); err != nil || (len(rows) == 0) != want {
								t.Errorf("%s, episode %d: a search has %d, %v; refused %v", when, of.Episode, len(rows), err, want)
							}
						}
					}
					if blocked == "" {
						return
					}
					if all {
						_, err = s.Unblock(ctx, blocked)
					} else {
						err = s.setTitleBlock(ctx, title, blocked, name, false, nil)
					}
					if rows, rerr := s.SearchForKeep(ctx, title, core.KeepAsker{Profile: "1080p"}); err != nil || rerr != nil || len(rows) != 1 || s.KeptRefused(title.Key, core.Release{ID: id(3), Protocol: protocol}, time.Time{}) {
						t.Errorf("let in again: a search has %d, %v, %v", len(rows), err, rerr)
					}
				})
			}
		}
	}
}

// Play leaves out what resembles a release that was blocked from the title's page, also when it
// is to be kept. Keep's own rankings do not.
func TestWhoGoesByWhatResembles(t *testing.T) {
	film := matrixTitle()
	blocked := core.Release{ID: "blocked", Name: "The.Signal.1999.1080p.WEB-DL.H264-GRP", Protocol: core.ProtocolUsenet}
	other := blocked
	other.ID = "other"
	s := New(&fakeIndexer{}, nil, store.OpenTest(t), testCfg(), Options{})
	defer s.Close()
	if _, err := s.Block(t.Context(), BlockRequest{ReleaseID: blocked.ID, Name: blocked.Name, TitleKey: film.Key}, "no"); err != nil {
		t.Fatal(err)
	}
	kept := core.WithKeptBackground(t.Context())
	for name, tc := range map[string]struct {
		ctx  context.Context
		rel  core.Release
		want bool
	}{
		"Play": {t.Context(), other, true}, "Play of what is to be kept": {core.WithExplicitPlay(kept), other, true},
		"Keep": {kept, other, false}, "Keep, the blocked one": {kept, blocked, true},
		"Keep, an episode of it": {kept, core.Release{ID: "episode", Name: blocked.Name, Target: &core.ReleaseTarget{PackID: blocked.ID}}, true},
	} {
		if got := s.rankRejection(tc.ctx, rankEnv{}, film.Key, tc.rel); (got != "") != tc.want {
			t.Errorf("%s: %q, left out %v", name, got, tc.want)
		}
	}
}

// The later word of a person counts: a copy they chose after the block stays, one they
// chose before it goes, and a block without a time takes away what nobody chose alone. A
// mark that Ether sets later is no word.
func TestRefusedByTheLaterWord(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.UnixMilli(1_900_000_000_000)
	blocked := now
	s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{Now: func() time.Time { return now }})
	defer s.Close()
	film := matrixTitle()
	title, all := core.Release{ID: "title", Name: "A", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent}, core.Release{ID: "all", Name: "B", InfoHash: strings.Repeat("cd", 20), Protocol: core.ProtocolTorrent}
	s.rememberReleases(film, []core.Release{title, all})
	if err := s.setTitleBlock(ctx, film, title.ID, title.Name, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Block(ctx, BlockRequest{ReleaseID: all.ID, TitleKey: film.Key}, "no"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if err := s.MarkBad(ctx, all.ID, "broken"); err != nil {
		t.Fatal(err)
	}
	look := func(when string, before, nobody bool) {
		t.Helper()
		for _, r := range []core.Release{title, all} {
			for _, c := range []struct {
				name   string
				chosen time.Time
				want   bool
			}{{"nobody chose", time.Time{}, nobody}, {"chosen before", blocked.Add(-time.Minute), before}, {"chosen after", blocked.Add(time.Minute), false}} {
				if got := s.KeptRefused(film.Key, r, c.chosen); got != c.want {
					t.Errorf("%s: %s, %s: %v", when, r.ID, c.name, got)
				}
			}
		}
	}
	look("blocked", true, true)
	s.loadPersisted(ctx)
	look("read again", true, true)
	for _, table := range []string{"resolver_title_blocks", "resolver_bad"} {
		if _, err := db.ExecContext(ctx, `UPDATE `+table+` SET blocked_at=0`); err != nil {
			t.Fatal(err)
		}
	}
	s.loadPersisted(ctx)
	look("from before the update", false, true)
	// Said again, it has a time.
	if err := s.setTitleBlock(ctx, film, title.ID, title.Name, true, nil); err != nil {
		t.Fatal(err)
	}
	if !s.KeptRefused(film.Key, title, blocked.Add(time.Minute)) {
		t.Error("blocked again, and the copy from before stays")
	}
}

// A strict pin whose release is blocked, for its title or for all, under its ID or another,
// keeps nothing else from the title while the block stands, and does again after it. What
// follows the pins hears of it, here and on another server.
func TestBlockedPinChoosesNothing(t *testing.T) {
	ctx := t.Context()
	film, show := matrixTitle(), episodeTitle()
	pinned := core.Release{ID: "pinned", Name: "A", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent}
	twin := pinned
	twin.ID = "twin"
	other := core.Release{ID: "other", Name: "B", InfoHash: strings.Repeat("cd", 20), Protocol: core.ProtocolTorrent}
	db := store.OpenTest(t)
	heard := map[string]int{}
	open := func(name string) *Service {
		s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{PinChanged: func(key core.RatingKey) {
			if key == film.Key {
				heard[name]++
			}
		}})
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	s := open("here")
	s.rememberReleases(film, []core.Release{pinned, other, twin})
	if _, err := s.Pin(ctx, film.Key, film.Title, pinned, ""); err != nil {
		t.Fatal(err)
	}
	there, told := open("there"), &toldBus{}
	s.SetBus(told)
	everywhere := func(id string) func(bool) error {
		return func(blocked bool) (err error) {
			if blocked {
				_, err = s.Block(ctx, BlockRequest{ReleaseID: id, TitleKey: show.Key}, "no")
			} else {
				_, err = s.Unblock(ctx, id)
			}
			return err
		}
	}
	for _, tc := range []struct {
		name  string
		block func(bool) error
	}{
		{"for the title", func(blocked bool) error { return s.setTitleBlock(ctx, film, pinned.ID, pinned.Name, blocked, nil) }},
		{"for all, from another title", everywhere(pinned.ID)},
		{"for all, under another ID", everywhere(twin.ID)},
	} {
		for _, blocked := range []bool{true, false} {
			clear(heard)
			told.hints = nil
			if err := tc.block(blocked); err != nil {
				t.Fatal(tc.name, err)
			}
			there.applyRemote(ctx, told.hints, false)
			for name, on := range map[string]*Service{"here": s, "there": there} {
				_, strict := on.strictPinFor(film.Key)
				if on.PinBlocked(film.Key) != blocked || strict == blocked || on.KeepBars(film.Key, other) == blocked || on.KeepBars(film.Key, pinned) {
					t.Errorf("%s, %s, blocked %v: the pin is %v and counts %v, another is barred %v, its own %v", tc.name, name, blocked, on.PinBlocked(film.Key), strict, on.KeepBars(film.Key, other), on.KeepBars(film.Key, pinned))
				}
				if heard[name] == 0 {
					t.Errorf("%s, blocked %v: nobody hears of the pin %s", tc.name, blocked, name)
				}
			}
		}
	}
}

// What Ether itself found to be of no use bars a release from every title, whoever chose it.
// What a person blocks does not: that is asked with what is known of the copy (KeptRefused).
func TestKeepBarsWhatEtherFound(t *testing.T) {
	film := matrixTitle()
	s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
	defer s.Close()
	broken, blocked := core.Release{ID: "broken", Name: "A", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent}, core.Release{ID: "blocked", Name: "B", InfoHash: strings.Repeat("cd", 20), Protocol: core.ProtocolTorrent}
	if err := s.MarkBad(t.Context(), broken.ID, "broken"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Block(t.Context(), BlockRequest{ReleaseID: blocked.ID, TitleKey: film.Key}, "no"); err != nil {
		t.Fatal(err)
	}
	if !s.KeepBars(film.Key, broken) || s.KeepBars(film.Key, blocked) || !s.KeptRefused(film.Key, blocked, time.Time{}) || s.KeptRefused(film.Key, broken, time.Time{}) {
		t.Errorf("broken: %v, blocked: %v", s.KeepBars(film.Key, broken), s.KeepBars(film.Key, blocked))
	}
}

// A post that nobody has read is known by its ID alone after a restart: another release of
// the same poster, day and size is not refused for it, in Play neither. Nor is it when the
// articles are known.
func TestBlockOfWhatOnlyResembles(t *testing.T) {
	film, day := matrixTitle(), time.Unix(1_800_000_000, 0)
	post := func(id, content string) core.Release {
		return core.Release{ID: id, Name: "Post." + id, Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Title: "The Signal", Year: 1999, Height: 1080, Group: "GRP"}, Poster: "somebody@example.com", UsenetDate: day, Size: 5_000_000_000, ContentID: content}
	}
	for _, articles := range []string{"", "nzb:" + strings.Repeat("e", 64)} {
		s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
		defer s.Close()
		blocked, other := post("blocked", articles), post("other", "")
		if blocked.UploadContentID() == "" || blocked.UploadContentID() != other.UploadContentID() {
			t.Fatal("they do not resemble each other")
		}
		storeResult(t, s, film.Key, blocked)
		if _, err := s.Block(t.Context(), BlockRequest{ReleaseID: blocked.ID, TitleKey: film.Key, Name: blocked.Name}, "no"); err != nil {
			t.Fatal(err)
		}
		if !s.KeptRefused(film.Key, blocked, time.Time{}) || !s.isBadRelease(blocked) {
			t.Errorf("articles %q: it is not blocked", articles)
		}
		if s.KeptRefused(film.Key, other, time.Time{}) || s.isBadRelease(other) || articles == "" && s.rejectedFor(film.Key, other) {
			t.Errorf("articles %q: another release is blocked with it", articles)
		}
	}
}

// Keep goes by what the blocked release holds, also where the block for Play has more: who
// posted what of the title, when and how large it is, of an NZB that was read once or that a
// search just brought. Of an episode that is a hash.
func TestKeepRefusesByExactKeysOnly(t *testing.T) {
	articles := "nzb:" + strings.Repeat("e", 64)
	for _, title := range []*core.Title{matrixTitle(), episodeTitle()} {
		for _, known := range []string{"read once", "just found"} {
			db := store.OpenTest(t)
			post := func(id, content string) core.Release {
				r := core.Release{ID: id, Name: "Post." + id, Protocol: core.ProtocolUsenet, Poster: "somebody@example.com", UsenetDate: time.Unix(1_800_000_000, 0), Size: 5_000_000_000, ContentID: content, Info: core.ReleaseInfo{Title: "The Signal", Year: 1999, Height: 1080}}
				if title.Key.Kind() == core.KindEpisode {
					r.Target = &core.ReleaseTarget{Season: title.Key.Season(), Episode: title.Key.Episode()}
					r.Info = core.ReleaseInfo{Title: "Boundary Bay", Seasons: []int{1}, Episodes: []int{3}, Height: 1080}
				}
				return r
			}
			blocked, again, other := post("blocked", articles), post("again", articles), post("other", "")
			if known == "read once" {
				again.ContentID = "" // its source does not say it
				for _, r := range []core.Release{blocked, again} {
					if _, err := db.ExecContext(t.Context(), `INSERT INTO resolver_content_links(release_id,content_id,prefetch_id,updated_at) VALUES(?,?,?,?)`,
						r.ID, r.ScopedContentID(articles), r.UploadContentID(), time.Now().Unix()); err != nil {
						t.Fatal(err)
					}
				}
			}
			s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
			defer s.Close()
			if known == "just found" {
				s.rememberReleases(title, []core.Release{blocked})
			}
			if _, err := s.Block(t.Context(), BlockRequest{ReleaseID: blocked.ID, Name: blocked.Name}, "no"); err != nil {
				t.Fatal(err)
			}
			if !s.KeptRefused(title.Key, blocked, time.Time{}) || !s.KeptRefused(title.Key, again, time.Time{}) {
				t.Errorf("%s, %s: it is not refused", title.Key, known)
			}
			if known == "just found" && !s.isBadRelease(other) {
				t.Errorf("%s, %s: the block is another one for Play than it was", title.Key, known)
			}
			if s.KeptRefused(title.Key, other, time.Time{}) {
				t.Errorf("%s, %s: another release is refused with it", title.Key, known)
			}
		}
	}
}

// A block of a whole torrent goes when one of its episodes is let in or pinned, whichever.
// One of an episode goes with that episode alone.
func TestLettingInAnEpisodeOfABlockedPack(t *testing.T) {
	title := episodeTitle()
	of := func(episode int) core.Release {
		r := core.Release{ID: fmt.Sprint("episode", episode), Name: "Pack", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent}
		if episode == 0 {
			r.ID = "whole"
		} else {
			r.Target = &core.ReleaseTarget{Season: 1, Episode: episode, PackID: "whole"}
		}
		return r
	}
	for _, c := range []struct {
		blocked, letIn int  // an episode, 0: as a whole
		still          bool // episode 3 is refused
	}{
		{0, 0, false}, {0, 3, false}, {0, 4, false},
		{3, 0, true}, {3, 3, false}, {3, 4, true},
	} {
		for _, pin := range []bool{false, true} {
			s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
			defer s.Close()
			s.rememberReleases(&core.Title{}, []core.Release{of(0), of(3), of(4)})
			if _, err := s.Block(t.Context(), BlockRequest{ReleaseID: of(c.blocked).ID}, "no"); err != nil {
				t.Fatal(err)
			}
			if !s.KeptRefused(title.Key, of(3), time.Time{}) || s.KeptRefused(title.Key+1, of(4), time.Time{}) != (c.blocked == 0) {
				t.Fatalf("%+v: the block is another one", c)
			}
			var err error
			if pin {
				_, err = s.Pin(t.Context(), title.Key+core.RatingKey(max(c.letIn-3, 0)), "", of(c.letIn), "")
			} else {
				_, err = s.Unblock(t.Context(), of(c.letIn).ID)
			}
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				t.Fatal(err)
			}
			if got := s.KeptRefused(title.Key, of(3), time.Time{}); got != c.still {
				t.Errorf("%+v, pinned %v: refused %v", c, pin, got)
			}
			if s.KeptRefused(title.Key+1, of(4), time.Time{}) {
				t.Errorf("%+v, pinned %v: the other episode is refused", c, pin)
			}
		}
	}
}

// A torrent that is blocked for all titles is let in by any of its IDs, also by one that
// was never blocked.
func TestUnblockByAnotherID(t *testing.T) {
	film, hash := matrixTitle(), strings.Repeat("ab", 20)
	for _, by := range []string{"twin", "vault-bt:" + hash} {
		s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
		defer s.Close()
		one := core.Release{ID: "one", Name: "A", InfoHash: hash, Protocol: core.ProtocolTorrent}
		twin := one
		twin.ID, twin.Name = "twin", "B"
		s.rememberReleases(film, []core.Release{one, twin})
		if _, err := s.Block(t.Context(), BlockRequest{ReleaseID: "one"}, "no"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Unblock(t.Context(), by); err != nil {
			t.Fatal(by, err)
		}
		if s.KeptRefused(film.Key, one, time.Time{}) {
			t.Errorf("%s: it is still refused", by)
		}
	}
}

// A block of an NZB that is known by the library's row alone, or from the stored lists after
// a restart, knows its articles as well: they are refused for other titles under another ID,
// and the block goes with the one that is lifted or pinned under such an ID.
func TestBlockOfAnNZBKnowsItsArticles(t *testing.T) {
	film, other := matrixTitle(), episodeTitle()
	articles := "nzb:" + strings.Repeat("e", 64)
	for _, id := range []string{"vault-" + articles, "listed"} {
		again := core.Release{ID: "again", Name: "Another.Post", Protocol: core.ProtocolUsenet, ContentID: articles}
		for _, ends := range []string{"unblock", "pin"} {
			ctx := t.Context()
			s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
			defer s.Close()
			storeResult(t, s, film.Key, core.Release{ID: "listed", Name: "A.Post", Protocol: core.ProtocolUsenet, ContentID: articles})
			if _, err := s.Block(ctx, BlockRequest{ReleaseID: id}, "no"); err != nil {
				t.Fatal(err)
			}
			if !s.KeptRefused(film.Key, again, time.Time{}) || !s.KeptRefused(other.Key, again, time.Time{}) {
				t.Errorf("%s: its articles are not refused", id)
			}
			var err error
			if ends == "pin" {
				_, err = s.Pin(ctx, film.Key, film.Title, again, "")
			} else {
				s.rememberReleases(film, []core.Release{again})
				_, err = s.Unblock(ctx, again.ID)
			}
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				t.Fatal(err)
			}
			if s.KeptRefused(film.Key, again, time.Time{}) || s.KeptRefused(other.Key, again, time.Time{}) {
				t.Errorf("%s: still refused after the %s", id, ends)
			}
		}
	}
}

// A file of one episode is that episode, whether its source says so or nobody does.
func TestBlockOfAFileOfOneEpisode(t *testing.T) {
	ctx := t.Context()
	title := episodeTitle()
	listed := core.Release{ID: "one", Name: "Boundary.Bay.S01E03.1080p.WEB-DL.H264-GRP", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent, Target: &core.ReleaseTarget{Season: 1, Episode: 3}}
	s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
	defer s.Close()
	storeResult(t, s, title.Key, listed) // from before a restart, so nothing says whose it is
	if _, err := s.Block(ctx, BlockRequest{ReleaseID: listed.ID}, "no"); err != nil {
		t.Fatal(err)
	}
	kept := core.Release{ID: "again", Name: listed.Name, InfoHash: listed.InfoHash, Protocol: core.ProtocolTorrent}
	if !s.KeptRefused(title.Key, kept, time.Time{}) || s.KeptRefused(title.Key+1, kept, time.Time{}) {
		t.Error("it is refused for another episode, or not for its own")
	}
}

// What a lifted block had rejected for its title is let in again, also where the block was
// of another ID of the torrent.
func TestUnblockLetsTheTorrentInUnderEachID(t *testing.T) {
	ctx := t.Context()
	film := matrixTitle()
	a := core.Release{ID: "a", Name: "A", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent}
	b := a
	b.ID = "b"
	s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
	defer s.Close()
	s.rememberReleases(film, []core.Release{a, b})
	for _, r := range []core.Release{a, b} {
		if _, err := s.Block(ctx, BlockRequest{ReleaseID: r.ID, TitleKey: film.Key}, "no"); err != nil {
			t.Fatal(err)
		}
	}
	if s.rankRejection(ctx, rankEnv{}, film.Key, a) == "" {
		t.Fatal("Play takes it")
	}
	if _, err := s.Unblock(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if why := s.rankRejection(ctx, rankEnv{}, film.Key, a); why != "" || s.isBadRelease(a) || s.KeptRefused(film.Key, a, time.Time{}) {
		t.Errorf("still blocked: %q", why)
	}
}

// Whom a person pins gets the torrent, whatever blocks it for all titles under other IDs.
func TestPinLiftsTheBlockOfItsTorrent(t *testing.T) {
	ctx := t.Context()
	film := matrixTitle()
	a := core.Release{ID: "a", Name: "A", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent}
	b := a
	b.ID = "b"
	s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
	defer s.Close()
	s.rememberReleases(film, []core.Release{a}) // the other one is new to the server
	if _, err := s.Block(ctx, BlockRequest{ReleaseID: a.ID, TitleKey: film.Key}, "no"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pin(ctx, film.Key, film.Title, b, ""); err != nil {
		t.Fatal(err)
	}
	if s.PinBlocked(film.Key) || s.KeptRefused(film.Key, b, time.Time{}) {
		t.Error("it is refused still")
	}
}

// A torrent that is blocked for all titles under one ID is, for Play, only that ID: from
// another source it is ranked as before. The list of blocks does not show the torrent, nor
// is it found there by it. Without the block of one title the other kind stands, both ways.
func TestBlockedTorrentInPlayAndLists(t *testing.T) {
	ctx := t.Context()
	film, hash := matrixTitle(), strings.Repeat("ab", 20)
	twin := func(id string) core.Release {
		r := rel(id, "The.Signal.1999.1080p.BluRay.x264-TWIN", 9000)
		r.Protocol, r.InfoHash = core.ProtocolTorrent, hash
		return r
	}
	s := New(&fakeIndexer{releases: append(movieReleases(), twin("b"))}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
	defer s.Close()
	s.rememberReleases(film, []core.Release{twin("a")})
	ranked := func() ConsoleRelease {
		t.Helper()
		found, err := s.SearchReleases(ctx, film, SearchOptions{Fresh: true})
		if err != nil {
			t.Fatal(err)
		}
		return findRelease(t, found, "b")
	}
	before := ranked()
	if before.Rejected || before.Rank == 0 {
		t.Fatalf("before the block: %+v", before)
	}
	s.con.mu.Lock()
	s.con.recent["a"] = rememberedRelease{rel: twin("a")} // from no title's search
	s.con.mu.Unlock()
	if _, err := s.Block(ctx, BlockRequest{ReleaseID: "a", Name: "Twin"}, "no"); err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"at once", "read again"} {
		if after := ranked(); after.Rejected || after.Rank != before.Rank || s.isBadRelease(twin("b")) || !s.isBadRelease(twin("a")) {
			t.Errorf("%s: rank %d, was %d, rejected for %q", when, after.Rank, before.Rank, after.Reason)
		}
		if !s.KeptRefused(film.Key, twin("b"), time.Time{}) {
			t.Errorf("%s: Keep takes it", when)
		}
		s.loadPersisted(ctx)
	}
	all, total, err := s.Blocklist(ctx, BlockFilter{})
	said, _ := json.Marshal(all)
	if err != nil || total != 1 || strings.Contains(string(said), hash) {
		t.Errorf("listed: %d %s %v", total, said, err)
	}
	if _, total, err = s.Blocklist(ctx, BlockFilter{Query: hash[:12]}); err != nil || total != 0 {
		t.Errorf("found by the torrent: %d %v", total, err)
	}
	if err := s.setTitleBlock(ctx, film, "b", "Twin", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Unblock(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if !s.KeptRefused(film.Key, twin("a"), time.Time{}) || s.KeptRefused(film.Key+1, twin("a"), time.Time{}) {
		t.Error("the general block is lifted, and that of the title stands")
	}
	if _, err := s.Block(ctx, BlockRequest{ReleaseID: "a", Name: "Twin"}, "no"); err != nil {
		t.Fatal(err)
	}
	if err := s.setTitleBlock(ctx, film, "b", "Twin", false, nil); err != nil {
		t.Fatal(err)
	}
	if !s.KeptRefused(film.Key, twin("b"), time.Time{}) || !s.KeptRefused(film.Key+1, twin("b"), time.Time{}) {
		t.Error("the block of the title is lifted, and the general one stands")
	}
}

// toldBus has what is told to the other servers.
type toldBus struct{ hints []string }

func (b *toldBus) Publish(_ context.Context, _ string, payload []byte) error {
	_, hint := clusterbus.Untag(payload)
	b.hints = append(b.hints, string(hint))
	return nil
}
func (b *toldBus) Subscribe(string, func([]byte)) func() { return func() {} }

// A pin of one title leaves the block that was made for another in force. Whoever hears of the
// change meanwhile asks when that is so again.
func TestBlockOfAnotherTitleIsToldLast(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	film, show := matrixTitle(), episodeTitle()
	r := core.Release{ID: "own", Name: "A", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent}
	var s *Service
	var heard []bool
	open := func() {
		s = New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{BlocksChanged: func() { heard = append(heard, s.KeptRefused(film.Key, r, time.Time{})) }})
		t.Cleanup(func() { _ = s.Close() })
	}
	open()
	s.rememberReleases(film, []core.Release{r})
	if _, err := s.Block(ctx, BlockRequest{ReleaseID: r.ID, TitleKey: film.Key}, "no"); err != nil {
		t.Fatal(err)
	}
	open() // it no longer knows whose block it is
	heard = nil
	if _, err := s.Pin(ctx, show.Key, show.Title, r, ""); err != nil {
		t.Fatal(err)
	}
	if refused := s.KeptRefused(film.Key, r, time.Time{}); !refused || len(heard) == 0 || !heard[len(heard)-1] {
		t.Errorf("refused %v, and who hears of it is told %v", refused, heard)
	}
}

// Whoever listens hears of each change of what a person blocks, here or on another
// server, and finds it in memory; of nothing else.
func TestBlocksChangedIsTold(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	film := matrixTitle()
	r := core.Release{ID: "own", Name: "A", InfoHash: strings.Repeat("ab", 20), Protocol: core.ProtocolTorrent}
	var here, there *Service
	heard := map[string][]bool{}
	open := func(name string, s **Service) {
		*s = New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{BlocksChanged: func() {
			heard[name] = append(heard[name], (*s).KeptRefused(film.Key, r, time.Time{}))
		}})
		t.Cleanup(func() { _ = (*s).Close() })
	}
	open("here", &here)
	open("there", &there)
	told := &toldBus{}
	here.SetBus(told)
	twin := r // under another ID
	twin.ID = "twin"
	here.rememberReleases(film, []core.Release{r, twin})
	for _, tc := range []struct {
		name string
		do   func() error
		want string
	}{
		{"blocked for the title", func() error { return here.setTitleBlock(ctx, film, r.ID, r.Name, true, nil) }, "x"},
		{"let in", func() error { return here.setTitleBlock(ctx, film, r.ID, r.Name, false, nil) }, "."},
		{"blocked for all", func() error { _, err := here.Block(ctx, BlockRequest{ReleaseID: r.ID}, "no"); return err }, "x"},
		{"let in", func() error { _, err := here.Unblock(ctx, r.ID); return err }, "."},
		{"another ID of the torrent blocked for all", func() error { _, err := here.Block(ctx, BlockRequest{ReleaseID: twin.ID}, "no"); return err }, "x"},
		{"both", func() error { _, err := here.Block(ctx, BlockRequest{ReleaseID: r.ID}, "no"); return err }, "x"},
		{"let in", func() error { _, err := here.Unblock(ctx, twin.ID); return err }, "."},
		{"marked by itself", func() error { return here.MarkBad(ctx, r.ID, "broken") }, ""},
	} {
		clear(heard)
		told.hints = nil
		if err := tc.do(); err != nil {
			t.Fatal(tc.name, err)
		}
		if said := strings.Join(told.hints, " "); said == "" || strings.Contains(said, r.InfoHash) {
			t.Errorf("%s: other servers are told %q", tc.name, said)
		}
		there.applyRemote(ctx, told.hints, false)
		if a, b := here.KeptRefused(film.Key, r, time.Time{}), there.KeptRefused(film.Key, r, time.Time{}); a != b {
			t.Errorf("%s: refused %v here and %v there", tc.name, a, b)
		}
		for _, name := range []string{"here", "there"} {
			got := ""
			if said := heard[name]; len(said) > 0 {
				if got = "."; said[len(said)-1] {
					got = "x"
				}
			}
			if got != tc.want {
				t.Errorf("%s: %s heard %q, want %q", tc.name, name, got, tc.want)
			}
		}
	}
	// What was noted beside a block is gone for any title.
	clear(heard)
	there.applyRemote(ctx, []string{"rejections"}, false)
	if len(heard["there"]) != 1 {
		t.Errorf("the rejections are read again: told %d times", len(heard["there"]))
	}
	clear(heard)
	there.applyRemote(ctx, nil, true)
	if len(heard["there"]) != 1 {
		t.Errorf("all is read again: told %d times", len(heard["there"]))
	}
}

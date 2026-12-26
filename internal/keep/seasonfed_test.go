package keep

import (
	"cmp"
	"context"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// fedHousehold is a household with feeds. Its shows are named "Series Number1" and
// so on.
type fedHousehold struct {
	*household
	rows   []fedRow
	broken error // of all reads of the feeds
	unread error // of those for a title
	// What the ranking says of all, and what is known of an anime.
	refuses error
	cold    bool
	anime   bool                                       // the shows are one, and all of it is loaded
	bad     core.RatingKey                             // it cannot be read
	hidden  bool                                       // the catalogue leaves the shows out
	gaps    func(what string, e *core.Title) (no bool) // of the stored file list of a pack
	leaves  func(profile, what string) bool            // the profile takes no such release
	asked   []int                                      // of how many NZBs the store was asked each time
	parts   []int                                      // of how many episodes each judgement was
	reads   struct{ rows, titles, since, loads, hidden int }
}

type fedRow struct {
	core.Release
	first time.Time
	step  int
}

func newFedHousehold(t *testing.T) *fedHousehold {
	t.Helper()
	w := &fedHousehold{household: newHousehold(t)}
	w.offers = func(core.ListedEpisode) string { return "" } // a search finds nothing
	w.answer = core.SourceAnswered
	feeds := &Feeds{
		Rows: func(_ context.Context, keys []string, _ *core.FeedPlace, _ int) (out []core.FedRelease, _ *core.FeedPlace, _ error) {
			w.reads.rows++
			for _, r := range w.rows {
				if slices.ContainsFunc(releaseparse.FeedKeys(r.Release), func(key string) bool { return slices.Contains(keys, key) }) {
					out = append(out, core.FedRelease{Release: r.Release, First: r.first})
				}
			}
			return out, nil, errors.Join(w.broken, w.unread)
		},
		Since: func(_ context.Context, after core.FeedMark, n int) (out []core.FeedNews, _ error) {
			w.reads.since++
			rows := slices.Clone(w.rows)
			slices.SortStableFunc(rows, func(a, b fedRow) int { return cmp.Or(a.first.Compare(b.first), cmp.Compare(a.ID, b.ID)) })
			for _, r := range rows {
				if c := cmp.Or(r.first.Compare(after.First), cmp.Compare(r.ID, after.ID)); c > 0 && len(out) < n {
					out = append(out, core.FeedNews{FeedMark: core.FeedMark{First: r.first, FeedPlace: core.FeedPlace{ID: r.ID, Source: r.IndexerID}}, Keys: releaseparse.FeedKeys(r.Release)})
				}
			}
			return out, w.broken
		},
		Titles: func(_ context.Context, keys []core.RatingKey) (out []core.Title, _ error) {
			w.reads.titles += len(keys)
			for _, key := range keys {
				t := core.Title{Key: key, Type: core.TypeShow, Title: fmt.Sprintf("Series Number%d", key.TMDB()), Year: 2020, IDs: core.IDs{TMDB: key.TMDB()}}
				if key.Kind() == core.KindMovie {
					t = fedFilm(key)
				} else if w.cold || w.anime {
					t.Language, t.Genres, t.Keywords = "ja", []string{"Animation"}, []string{"anime"}
				}
				if w.hidden {
					w.reads.hidden++
				} else {
					out = append(out, t)
				}
			}
			return out, nil
		},
		Anime: func(*core.Title) ([]string, bool) { return nil, !w.cold },
		Load:  func(*core.Title) { w.reads.loads++ },
		Title: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			if key == w.bad {
				return nil, errors.New("not this one")
			}
			if key.Kind() == core.KindMovie {
				film := fedFilm(key)
				return &film, nil
			}
			e, ok := w.episode[key]
			if !ok {
				return nil, core.ErrNotFound
			}
			return &core.Title{Key: key, Type: core.TypeEpisode, ShowKey: key.Parent().Parent(), IDs: e.IDs, Season: e.Season, Episode: e.Episode, Released: e.AirDate}, nil
		},
		PackEpisodes: func(_ context.Context, rows []core.Release, titles []*core.Title) (has []bool, known bool, _ error) {
			for _, t := range titles {
				has = append(has, w.gaps == nil || !w.gaps(w.names[rows[0].InfoHash], t))
			}
			return has, w.gaps != nil, nil
		},
		Rank: func(_ context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, _ func() bool) (out []core.KeepSeasonReview) {
			w.parts = append(w.parts, len(titles))
			for _, t := range titles {
				r := core.KeepReview{Ranked: true}
				for _, rel := range rows {
					in := rel.Info
					if t.Title.Type == core.TypeEpisode && !slices.Contains(in.Seasons, t.Title.Season) || len(in.Episodes) > 0 && !slices.Contains(in.Episodes, t.Title.Episode) {
						continue
					}
					if w.leaves != nil && w.leaves(t.Profile, w.names[rel.InfoHash]) {
						continue
					}
					for _, have := range w.rows {
						if have.ID == rel.ID && have.IndexerID == rel.IndexerID && have.step > 0 {
							rel.Target = &core.ReleaseTarget{Season: t.Title.Season, Episode: t.Title.Episode}
							r.Eligible, r.Steps = append(r.Eligible, rel), append(r.Steps, have.step)
						}
					}
				}
				out = append(out, core.KeepSeasonReview{KeepReview: r, Err: w.refuses})
			}
			return out
		},
	}
	w.feeds = func() *Feeds { return feeds }
	w.term()
	return w
}

func fedFilm(key core.RatingKey) core.Title {
	return core.Title{Key: key, Type: core.TypeMovie, Title: fmt.Sprintf("Film Number%d", key.TMDB()), Year: 2020, IDs: core.IDs{TMDB: key.TMDB()}}
}

func fedHash(what string) string { return fmt.Sprintf("%x", sha1.Sum([]byte(what))) }

// brings has a feed list a torrent now, which is called what in the test: "e" and
// anything for a single episode, else a pack. With step 0 the ranking refuses it.
// The leader is not told.
func (w *fedHousehold) brings(what, source, name string, step int) {
	hash := fedHash(what)
	w.names[hash] = what
	w.rows = append(w.rows, fedRow{first: w.clock.db, step: step, Release: core.Release{ID: what + "@" + source, IndexerID: source, Name: name, InfoHash: hash,
		Protocol: core.ProtocolTorrent, Size: 9, Info: releaseparse.Parse(name)}})
}

func (w *fedHousehold) edit(k Keep, e ShowEdit) {
	w.t.Helper()
	must(wishes(w.s).EditShow(w.t.Context(), actor(2, "sources.manage"), k.ID, must(w.s.Get(w.t.Context(), k.ID)).Revision, e))
}

func (w *fedHousehold) later(d time.Duration) {
	w.clock.db = w.clock.db.Add(d)
	w.clock.t = w.clock.db
}

// told has the leader hear of the feeds and do all there is to do.
func (w *fedHousehold) told() time.Duration {
	w.t.Helper()
	w.seasons.FeedsRead()
	return w.work()
}

// settles does what there is to do until every season was searched for, and no
// hint is held back.
func (w *fedHousehold) settles() {
	w.t.Helper()
	for range 50 {
		w.work()
		var left int
		check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COUNT(*) FROM keep_seasons WHERE waits=?`, SeasonWaitsSearch).Scan(&left))
		if left == 0 {
			w.later(2 * hintEvery)
			w.work()
			w.reads.rows = 0
			return
		}
		w.later(time.Minute)
	}
	w.t.Fatal("seasons still wait for their search")
}

func (w *fedHousehold) season(show int64, n int) string {
	w.t.Helper()
	return fmt.Sprintf("%+v", must(w.s.readSeason(w.t.Context(), seasonKey{core.ShowKey(show), n})))
}

const fedPack = "Series.Number1.S01.1080p.WEB.H264-GRP"

// What a feed brought is taken without a search: also when there never was one,
// and when one found nothing.
func TestFedSeason(t *testing.T) {
	w := newFedHousehold(t)
	w.brings("p1", "one", fedPack, 2)
	w.keep(1, 3)
	w.work()
	w.want("before any search", 0, []string{"p1"}, 1, 0)

	w.keep(2, 3)
	w.settles()
	searches := len(w.searches)
	if searches == 0 || w.missing() != 3 {
		t.Fatalf("%d searches, %d missing", searches, w.missing())
	}
	w.brings("e2", "one", "Series.Number2.S01E02.1080p.WEB.H264-GRP", 2)
	w.told()
	if !slices.Equal(w.sent, []string{"p1", "e2"}) || len(w.searches) != searches || w.missing() != 2 {
		t.Errorf("after a search that found nothing: sent %v, %d searches, %d missing", w.sent, len(w.searches), w.missing())
	}
}

// The releases of a search and of the feeds are judged together.
func TestFedAndSearchedTogether(t *testing.T) {
	for _, c := range []struct {
		name, offers string
		fed          int // the step of the feed's pack
		want         string
	}{
		{"the search's is better", "p:3*", 2, "p"},
		{"the feed's is better", "p:2*", 3, "f"},
		{"as good", "p:2*", 2, "p"},
		{"the feed's pack against singles as good", "e:2", 2, "f"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newFedHousehold(t)
			w.offers = func(e core.ListedEpisode) string {
				if c.offers == "e:2" {
					return fmt.Sprintf("e%d:2", e.Episode)
				}
				return c.offers
			}
			w.keep(1, 4)
			for len(w.searches) == 0 { // the search is made, and nothing is chosen yet
				turned(w.seasons.Next(t.Context()))
			}
			w.brings("f", "one", fedPack, c.fed)
			w.work()
			w.want(c.name, 1, []string{c.want}, 1, 0)
		})
	}
}

// One torrent of a search and of the feeds is one offer, with what either knows.
func TestFedJoinsByTorrent(t *testing.T) {
	hash := fedHash
	listed := func(what string, step int, private bool) seasonOffered {
		return seasonOffered{pick: Pick{Version: 1, Source: "search", Release: what, Content: hash(what), Name: "S01", Private: private}, step: step, pack: true, onAccount: true}
	}
	fed := func(what string, private bool) core.Release {
		return core.Release{ID: what, IndexerID: "feed", Name: fedPack, InfoHash: hash(what), Private: private, Protocol: core.ProtocolTorrent}
	}
	review := func(steps []int, rows ...core.Release) core.KeepSeasonReview {
		return core.KeepSeasonReview{KeepReview: core.KeepReview{Eligible: rows, Steps: steps}}
	}
	for _, c := range []struct {
		name   string
		stored []seasonOffered
		facts  seasonFacts
		of     core.KeepSeasonReview
		want   string // source, torrent, step, p: private, a: on an account
	}{
		{name: "as good", stored: []seasonOffered{listed("x", 2, false)}, of: review([]int{2}, fed("x", false)), want: "search x 2 a"},
		{name: "private in the feed alone", stored: []seasonOffered{listed("x", 2, false)}, of: review([]int{2}, fed("x", true)), want: "search x 2 pa"},
		{name: "private in the search alone, better in the feed", stored: []seasonOffered{listed("y", 2, false), listed("x", 1, true)}, facts: seasonFacts{private: map[string]bool{hash("x"): true}},
			of: review([]int{3}, fed("x", false)), want: "feed x 3 pa, search y 2 a"},
		{name: "private for another episode of the search", facts: seasonFacts{private: map[string]bool{hash("x"): true}, onAccount: map[string]bool{hash("x"): true}}, of: review([]int{1}, fed("x", false)), want: "feed x 1 pa"},
		{name: "private, and ruled out by the feed's ranking", stored: []seasonOffered{listed("x", 2, false)},
			of: core.KeepSeasonReview{KeepReview: core.KeepReview{RuledOut: []core.KeepRuledOut{{Release: fed("x", true)}}}}, want: "search x 2 pa"},
		{name: "from two feeds, among others", stored: []seasonOffered{listed("a", 3, false), listed("b", 1, false)}, of: review([]int{3, 2, 2, 1}, fed("c", false), fed("d", false), fed("d", false), fed("e", false)),
			want: "search a 3 a, feed c 3 , feed d 2 , search b 1 a, feed e 1 "},
	} {
		c.facts.missing = []missingEpisode{{offers: c.stored}}
		c.facts.join([]int{0}, []core.KeepSeasonReview{c.of})
		var got []string
		for _, o := range c.facts.missing[0].offers {
			what := ""
			for _, name := range []string{"a", "b", "c", "d", "e", "x", "y"} {
				if hash(name) == o.pick.Content {
					what = name
				}
			}
			marks := ""
			if o.pick.Private {
				marks += "p"
			}
			if o.onAccount {
				marks += "a"
			}
			got = append(got, fmt.Sprint(o.pick.Source, " ", what, " ", o.step, " ", marks))
		}
		if s := strings.Join(got, ", "); s != c.want {
			t.Errorf("%s: %s, want %s", c.name, s, c.want)
		}
	}
}

// A pack that is known not to have an episode is not offered for it, by its stored
// file list or by what the last search said of it.
func TestFedPackGaps(t *testing.T) {
	w := newFedHousehold(t)
	w.gaps = func(what string, e *core.Title) bool { return e.Episode == 2 }
	w.files = func(release string, e core.ListedEpisode) bool { return release != "p" || e.Episode != 2 }
	k := w.keep(1, 2)
	w.settles()
	w.brings("p", "one", fedPack, 2)
	w.told()
	w.days(9, k)
	if !slices.Equal(w.sent, []string{"p"}) || w.missing() != 1 {
		t.Errorf("sent %v, %d missing", w.sent, w.missing())
	}

	// It is not offered from the last search either, whose list is older than what is
	// known of the files. Once only, for that is learnt from a pack that feeds list.
	for _, step := range []int{1, 2, 3} {
		w := newFedHousehold(t)
		w.offers = func(core.ListedEpisode) string { return "p:2" }
		w.gaps = func(string, *core.Title) bool { return true }
		w.brings("p", "one", fedPack, step)
		k := w.keep(1, 2)
		w.settles()
		w.days(2, k)
		if len(w.sent) != 0 || w.missing() != 2 {
			t.Errorf("the feed's of step %d: sent %v, %d missing", step, w.sent, w.missing())
		}
	}

	f := seasonFacts{missing: []missingEpisode{{lacking: map[string]bool{"0000000000000000000000000000000000000001": true}}, {}}}
	r := core.KeepSeasonReview{KeepReview: core.KeepReview{Steps: []int{1}, Eligible: []core.Release{{ID: "p", IndexerID: "one", Name: fedPack, InfoHash: "0000000000000000000000000000000000000001", Protocol: core.ProtocolTorrent}}}}
	f.join([]int{0, 1}, []core.KeepSeasonReview{r, r})
	if len(f.missing[0].offers) != 0 || len(f.missing[1].offers) != 1 {
		t.Errorf("offered %d and %d times", len(f.missing[0].offers), len(f.missing[1].offers))
	}
}

// What a feed says of a torrent's privacy counts for the search's offer of it, also
// when the feeds do not offer it any more, or it is not Keep's choice there.
func TestFedPrivateHoweverOld(t *testing.T) {
	for name, set := range map[string]func(*fedRow){
		"old":     func(r *fedRow) { r.first = r.first.Add(-30 * 24 * time.Hour) },
		"refused": func(r *fedRow) { r.step = 0 },
		"public":  func(r *fedRow) { r.Private = false },
	} {
		w := newFedHousehold(t)
		w.offers = func(core.ListedEpisode) string { return "p:2" }
		w.brings("p", "one", fedPack, 2)
		w.rows[0].Private = true
		set(&w.rows[0])
		w.keep(1, 2)
		var picks []Pick
		for range 50 {
			turned(w.seasons.Next(t.Context()))
			for _, j := range must(w.s.DueJobs(t.Context(), 10)) {
				p, _ := ParsePick(j.ResumeRelease)
				picks = append(picks, p)
			}
			if len(picks) > 0 {
				break
			}
		}
		if len(picks) != 1 || picks[0].Private != (name != "public") {
			t.Errorf("%s: %+v", name, picks)
		}
	}
}

// A season with many episodes is judged in parts, with one read of the rows.
func TestFedManyEpisodes(t *testing.T) {
	w := newFedHousehold(t)
	w.keep(1, 2*fedPart+1)
	w.settles()
	w.parts = nil
	last := fmt.Sprintf("Series.Number1.S01E%d.1080p.WEB.H264-GRP", 2*fedPart+1)
	w.brings("e-last", "one", last, 2)
	w.told()
	if len(w.parts) < 3 || !slices.Equal(w.parts[:3], []int{fedPart, fedPart, 1}) || slices.Max(w.parts) != fedPart || len(w.parts) > 3*w.reads.rows || !slices.Equal(w.sent, []string{"e-last"}) || w.missing() != 2*fedPart {
		t.Errorf("%d reads, parts of %v, sent %v, %d missing", w.reads.rows, w.parts, w.sent, w.missing())
	}
}

// Four feeds bring the episodes one by one and the same pack at once: one add.
func TestFedPackOfFourFeeds(t *testing.T) {
	w := newFedHousehold(t)
	w.keep(1, 6)
	w.settles()
	for n := range 4 {
		source := fmt.Sprint("feed", n)
		for e := 1; e <= 6; e++ {
			w.brings(fmt.Sprintf("e%d-%d", n, e), source, fmt.Sprintf("Series.Number1.S01E%02d.1080p.WEB.H264-G%d", e, n), 2)
		}
		w.brings("pack", source, fedPack, 2)
	}
	searches := len(w.searches)
	w.told()
	w.want("four feeds", searches, []string{"pack"}, 1, 0)
}

// A release that brings nothing is not sent again each week, though its rows are
// there and are listed on: with the end of its first week the feeds offer it no
// more.
func TestFedDeadRelease(t *testing.T) {
	for _, end := range []string{"refused", AttemptUnfit, attemptStalled} {
		t.Run(end, func(t *testing.T) {
			w := newFedHousehold(t)
			tries := 0
			w.ends = func(string) string { tries++; return end }
			k := w.keep(1, 1)
			w.settles()
			w.brings("dead", "one", fedPack, 2)
			w.told()
			for range 30 {
				w.later(24 * time.Hour)
				w.pass(k)
				w.told()
			}
			if tries == 0 || tries > releaseLeads+1 {
				t.Errorf("%d tries in a month", tries)
			}
		})
	}
}

// A hint for nothing writes nothing, not even to the season, and asks nobody.
func TestFedFalseHint(t *testing.T) {
	w := newFedHousehold(t)
	w.keep(1, 3, 2)
	w.keep(2, 2)
	w.settles()
	before := []string{w.season(1, 1), w.season(1, 2), w.season(2, 1)}
	searches, commits := len(w.searches), 0
	w.s.commit = func(tx *sql.Tx) error { commits++; return tx.Commit() }
	w.brings("refused", "one", "Series.Number1.S01E02.480p.WEB.H264-GRP", 0)
	w.brings("elsewhere", "one", "Series.Number3.S01E02.1080p.WEB.H264-GRP", 2)
	w.brings("unknown", "one", "Series.Number1.S01E09.1080p.WEB.H264-GRP", 2)
	w.told()
	if commits != 0 || len(w.searches) != searches || len(w.sent) != 0 || len(w.household.reads) != 0 {
		t.Errorf("%d commits, %d searches more, sent %v, read %v", commits, len(w.searches)-searches, w.sent, w.household.reads)
	}
	if after := []string{w.season(1, 1), w.season(1, 2), w.season(2, 1)}; !slices.Equal(after, before) {
		t.Errorf("the seasons are\n%v, were\n%v", after, before)
	}
	if w.reads.rows != 2 {
		t.Errorf("%d looks at the feeds' rows, want those of the show's seasons", w.reads.rows)
	}
	// Nothing new is no hint, whenever the leader hears of the feeds again.
	w.later(2 * hintEvery)
	w.told()
	if w.reads.rows != 2 {
		t.Errorf("%d looks without a new row", w.reads.rows)
	}
	// Others are, but not at once.
	w.brings("refused too", "one", "Series.Number1.S01E03.480p.WEB.H264-GRP", 0)
	w.told()
	w.later(time.Minute)
	w.brings("and this", "one", "Series.Number1.S01E01.480p.WEB.H264-GRP", 0)
	if wait := w.told(); w.reads.rows != 4 || wait > hintEvery {
		t.Errorf("%d looks within a minute, waits %s", w.reads.rows, wait)
	}
	w.later(hintEvery)
	w.work()
	if w.reads.rows != 6 || commits != 0 {
		t.Errorf("%d looks after the pause, %d commits", w.reads.rows, commits)
	}
}

// Whatever is lost, a row is found: the word that it came, the leader, or two days
// in which no server ran.
func TestFedHintLost(t *testing.T) {
	for name, then := range map[string]func(*fedHousehold, Keep){
		"the wake, until the daily look": func(w *fedHousehold, k Keep) { w.days(2, k) },
		"the wake, until the next page": func(w *fedHousehold, _ Keep) {
			w.later(time.Hour)
			w.brings("other", "two", "Series.Number9.S01E01.1080p.WEB.H264-GRP", 2)
			w.told()
		},
		"its place, for it was written down late": func(w *fedHousehold, _ Keep) {
			late := w.rows[0]
			w.rows = nil
			w.later(2 * time.Minute)
			w.brings("other", "two", "Series.Number9.S01E01.1080p.WEB.H264-GRP", 2)
			for range 3 {
				w.told()
			}
			w.rows = append(w.rows, late)
			w.told()
		},
		"the leader": func(w *fedHousehold, _ Keep) {
			w.seasons.FeedsRead()
			w.term()
			w.work()
		},
		"two days offline": func(w *fedHousehold, _ Keep) {
			w.later(48 * time.Hour)
			w.term()
			w.work()
		},
		"a query in the middle": func(w *fedHousehold, _ Keep) {
			must(w.db.ExecContext(w.t.Context(), `ALTER TABLE keep_seasons RENAME COLUMN waits TO gone`))
			w.seasons.FeedsRead()
			if _, err := w.seasons.readHints(w.t.Context(), w.clock.db); err == nil {
				w.t.Error("no error")
			}
			must(w.db.ExecContext(w.t.Context(), `ALTER TABLE keep_seasons RENAME COLUMN gone TO waits`))
			if wait := w.work(); wait <= 0 || wait > seasonRetry || len(w.sent) != 0 {
				w.t.Errorf("waits %s, sent %v", wait, w.sent)
			}
			w.later(seasonRetry)
			w.work()
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newFedHousehold(t)
			k := w.keep(1, 2)
			w.settles()
			w.brings("pack", "one", fedPack, 2)
			then(w, k)
			if !slices.Equal(w.sent, []string{"pack"}) || w.missing() != 0 {
				t.Errorf("sent %v, %d missing", w.sent, w.missing())
			}
		})
	}
}

// Where the feeds have no answer, a season is looked at as often as where they have
// nothing for it, an anime that is not loaded once more. Nothing is held up, and no
// error comes in a row.
func TestFedNoAnswer(t *testing.T) {
	// day is how often the feeds are asked, and fail, in a day of a season for which
	// they bring a pack and a search one of its two episodes.
	day := func(t *testing.T, set func(*fedHousehold)) (asked, failed int) {
		w := newFedHousehold(t)
		w.offers = func(e core.ListedEpisode) string {
			if e.Episode == 1 {
				return "e1:2"
			}
			return ""
		}
		set(w)
		w.keep(1, 2)
		end := w.clock.db.Add(24 * time.Hour)
		told := false
		for n := 0; w.clock.db.Before(end); n++ {
			if n > 1000 {
				t.Fatal("no rest")
			}
			if !told && end.Sub(w.clock.db) < 20*time.Hour {
				told = true
				w.brings("pack", "one", fedPack, 0)
				w.seasons.FeedsRead()
			}
			did, wait, err := w.seasons.Next(t.Context())
			if err != nil {
				failed++
			}
			if did || w.jobs() > 0 {
				continue
			}
			if wait <= 0 {
				wait = time.Hour
			}
			w.later(min(wait, time.Hour))
		}
		if !slices.Equal(w.sent, []string{"e1"}) {
			t.Errorf("sent %v", w.sent)
		}
		return max(w.reads.rows, w.reads.loads, w.reads.hidden), failed
	}
	usual, failed := day(t, func(*fedHousehold) {})
	if usual == 0 || failed != 0 {
		t.Fatalf("asked %d times, %d errors", usual, failed)
	}
	for name, c := range map[string]struct {
		set   func(*fedHousehold)
		more  int
		fails bool
	}{
		"a plugin ranks":           {set: func(w *fedHousehold) { w.refuses = errors.New("a plugin") }},
		"an anime is not loaded":   {set: func(w *fedHousehold) { w.cold = true }, more: 1},
		"the catalogue hides it":   {set: func(w *fedHousehold) { w.hidden = true }, more: 1}, // for its names, not a look
		"old rows are being keyed": {set: func(w *fedHousehold) { w.broken = core.ErrSourceUnavailable }},
		"they cannot be read":      {set: func(w *fedHousehold) { w.broken = errors.New("no database") }, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			asked, failed := day(t, c.set)
			// The new rows are asked for every ten minutes while they cannot be read.
			if asked > usual+c.more || c.fails != (failed > 0) || failed > 24*6+usual {
				t.Errorf("asked %d times, usually %d; %d errors", asked, usual, failed)
			}
		})
	}
}

// An anime is asked for again once what it needs had time to be loaded.
func TestFedLoadedLater(t *testing.T) {
	w := newFedHousehold(t)
	w.cold = true
	w.keep(1, 2)
	w.settles()
	w.brings("pack", "one", fedPack, 2)
	w.told()
	w.cold = false
	w.later(loadedAfter)
	w.work()
	if !slices.Equal(w.sent, []string{"pack"}) {
		t.Errorf("sent %v", w.sent)
	}
}

// A hint stays while there can be no lead: until the season rests no more, or an
// account has room again, at once if the accounts are changed.
func TestFedHintStays(t *testing.T) {
	w := newFedHousehold(t)
	w.keep(1, 2)
	w.settles()
	must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET misses=?,rests_until=?`, FirstTries, w.clock.db.Add(3*time.Hour).UnixMilli()))
	w.brings("pack", "one", fedPack, 2)
	if w.told(); w.reads.rows != 0 || len(w.sent) != 0 {
		t.Fatalf("%d looks while it rests, sent %v", w.reads.rows, w.sent)
	}
	w.later(3*time.Hour + time.Minute)
	if w.work(); !slices.Equal(w.sent, []string{"pack"}) {
		t.Errorf("after it: sent %v", w.sent)
	}

	// So does one whose look could not read the rows.
	w = newFedHousehold(t)
	w.keep(1, 2)
	w.settles()
	w.brings("pack", "one", fedPack, 2)
	feeds, fails := w.feeds(), 1
	rows := feeds.Rows
	feeds.Rows = func(ctx context.Context, keys []string, after *core.FeedPlace, n int) ([]core.FedRelease, *core.FeedPlace, error) {
		if fails--; fails >= 0 {
			return nil, nil, errors.New("not now")
		}
		return rows(ctx, keys, after, n)
	}
	w.seasons.FeedsRead()
	if _, _, err := w.seasons.Next(t.Context()); err == nil {
		t.Error("nobody was told")
	}
	if wait := w.work(); wait <= 0 || wait > seasonRetry || len(w.sent) != 0 {
		t.Errorf("after an error: waits %s, sent %v", wait, w.sent)
	}
	w.later(seasonRetry)
	if w.work(); !slices.Equal(w.sent, []string{"pack"}) {
		t.Errorf("ten minutes later: sent %v", w.sent)
	}

	for _, how := range []string{"in time", "accounts edited", "a download is over"} {
		w := newFedHousehold(t)
		full := true
		w.ends = func(string) string {
			if full {
				return "account-full"
			}
			return ""
		}
		w.keep(1, 2)
		w.keep(2, 2)
		w.settles()
		w.brings("first", "one", fedPack, 2)
		w.told()
		w.reads.rows = 0
		w.brings("second", "one", "Series.Number2.S01.1080p.WEB.H264-GRP", 2)
		if wait := w.told(); !slices.Equal(w.sent, []string{"first"}) || w.reads.rows != 0 || wait <= 0 || wait > HeldFor {
			t.Fatalf("%s: with no room sent %v, %d looks, waits %s", how, w.sent, w.reads.rows, wait)
		}
		// An add that was refused for room is no send: the release goes again, and
		// the season has not missed one more.
		if st := must(w.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), 1})); countOf(st.counts, "").Misses != 0 {
			t.Errorf("%s: %d misses", how, countOf(st.counts, "").Misses)
		}
		switch full = false; how {
		case "in time":
			w.later(HeldFor + time.Hour)
		case "accounts edited":
			must(w.s.AccountsEdited(t.Context()))
		default:
			check(t, w.s.WithLeaderTx(t.Context(), func(tx *sql.Tx) error { _, err := w.s.WithTx(tx).hasRoom(t.Context(), "cred", "a"); return err }))
			w.s.wakeForRoom(t.Context(), "a")
		}
		w.work()
		if len(w.sent) != 3 || !slices.Contains(w.sent, "second") || w.missing() != 0 {
			t.Errorf("%s: sent %v, %d missing", how, w.sent, w.missing())
		}
	}
}

// Hints and searches have their turns one after the other.
func TestFedHintsBesideSearches(t *testing.T) {
	w := newFedHousehold(t)
	for n := int64(1); n <= 40; n++ {
		w.keep(n, 1)
	}
	must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET look_at=NULL,waits=? WHERE show_key<=?`, SeasonWaitsRelease, core.ShowKey(20)))
	must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET look_at=NULL,waits=? WHERE show_key>?`, SeasonWaitsSearch, core.ShowKey(20)))
	for n := range 20 {
		w.brings(fmt.Sprint("e", n), "one", fmt.Sprintf("Series.Number%d.S01E01.1080p.WEB.H264-GRP", n+1), 0)
	}
	w.seasons.FeedsRead()
	for range 4 {
		turned(w.seasons.Next(t.Context()))
	}
	if len(w.searches) == 0 || w.reads.rows == 0 {
		t.Errorf("%d searches and %d looks for hints in four turns", len(w.searches), w.reads.rows)
	}
}

// What feeds hint at of a show only lists want comes after people's hints and their
// searches, and not while titles leave their lists: then it waits, without a time.
func TestFedHintsOfLists(t *testing.T) {
	const listed, person, searched = 1, 2, 3
	w := newFedHousehold(t)
	w.listed(listed, 1)
	w.keep(person, 1)
	w.keep(searched, 1)
	w.settles()
	must(w.db.ExecContext(t.Context(), `UPDATE keep_titles SET monitor=REPLACE(monitor,'"auto":true','"auto":true,"feeds":true') WHERE scope='show'`))
	w.brings("list", "one", "Series.Number1.S01E01.1080p.WEB.H264-GRP", 2)
	w.later(time.Second)
	w.brings("person", "one", "Series.Number2.S01E01.1080p.WEB.H264-GRP", 2)
	must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET look_at=NULL,waits=? WHERE show_key=?`, SeasonWaitsSearch, core.ShowKey(searched)))
	w.departs(0)
	w.seasons.FeedsRead()
	next := func() (string, time.Time) {
		t.Helper()
		season, may, at, err := w.seasons.choose(t.Context(), w.clock.db)
		check(t, err)
		if season == nil {
			return "", at
		}
		return fmt.Sprint(may, " ", season.show.TMDB()), at
	}
	for { // the rows are read
		more, err := w.seasons.readHints(t.Context(), w.clock.db)
		if check(t, err); !more {
			break
		}
	}
	is := func(what, want string) {
		t.Helper()
		if got, _ := next(); got != want {
			t.Fatalf("%s: %q, want %q", what, got, want)
		}
	}
	is("a person's hint", "hint 2")
	delete(w.seasons.hints.due, seasonKey{core.ShowKey(person), 1})
	is("a person's search", "search 3")
	must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET waits=? WHERE show_key=?`, SeasonWaitsRelease, core.ShowKey(searched)))
	if got, at := next(); got != "" || !at.IsZero() && !at.After(w.clock.db) {
		t.Fatalf("while titles leave: %q, waits until %v", got, at)
	}
	w.departs(ms(w.clock.db.Add(time.Hour)))
	must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET waits=? WHERE show_key=?`, SeasonWaitsSearch, core.ShowKey(searched)))
	w.seasons.hints.turn = false
	is("a person's search first", "search 3")
	must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET waits=? WHERE show_key=?`, SeasonWaitsRelease, core.ShowKey(searched)))
	is("then the list's hint", "hint 1")
}

// A show that takes nothing from feeds, one that gets nothing by itself, a
// household whose accounts take nothing, and one that watches no feeds get nothing
// from them, and their names are not even read.
func TestFedNotWanted(t *testing.T) {
	off := false
	for name, set := range map[string]func(*fedHousehold, Keep){
		"feeds off": func(w *fedHousehold, k Keep) { w.edit(k, ShowEdit{Feeds: &off}) },
		"auto off":  func(w *fedHousehold, k Keep) { w.edit(k, ShowEdit{Auto: &off}) },
		"adds off":  func(w *fedHousehold, _ Keep) { w.adds = false },
		"no feeds":  func(w *fedHousehold, _ Keep) { w.seasons.Feeds = func() *Feeds { return nil } },
	} {
		t.Run(name, func(t *testing.T) {
			w := newFedHousehold(t)
			k := w.keep(1, 2)
			w.settles()
			set(w, k)
			w.term()
			if name == "no feeds" {
				w.seasons.Feeds = func() *Feeds { return nil }
			}
			w.reads.titles = 0
			w.brings("pack", "one", fedPack, 2)
			w.told()
			if len(w.sent) != 0 || w.reads.rows != 0 || w.reads.titles != 0 && name != "adds off" {
				t.Errorf("sent %v, %d looks at the rows, %d titles", w.sent, w.reads.rows, w.reads.titles)
			}
		})
	}
}

// Among 38,000 films and 2,000 shows the 100 with seasons are found by those.
func TestFedShowsPlan(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	numbers := `WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<40000) `
	show, film := fmt.Sprint(int64(core.ShowKey(0))), fmt.Sprint(int64(core.MovieKey(0)))
	must(db.ExecContext(ctx, numbers+`INSERT INTO keep_titles(id,title_key,scope,slot,created_at,updated_at) SELECT n,CASE WHEN n<=2000 THEN `+show+` ELSE `+film+` END+n,CASE WHEN n<=2000 THEN 'show' ELSE 'title' END,'`+AutoSlot+`',0,0 FROM n`))
	must(db.ExecContext(ctx, numbers+`INSERT INTO keep_seasons(show_key,season) SELECT `+show+`+1+n/10,1+n%10 FROM n WHERE n<1000`))
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			must(db.ExecContext(ctx, `ANALYZE keep_titles`))
			must(db.ExecContext(ctx, `ANALYZE keep_seasons`))
		} else if store.DialectOf(db) == store.Postgres {
			continue // it knows nothing of the tables yet
		}
		if plan := explain(t, db, feedShowsSQL, []any{AutoSlot}); regexp.MustCompile(`(?m)SCAN (k|keep_titles)\b|Seq Scan on keep_titles`).MatchString(plan) {
			t.Errorf("statistics %t: all titles are read:\n%s", analyzed, plan)
		}
	}
	n := 0
	check(t, s.each(ctx, feedShowsSQL, func(rows *sql.Rows) error {
		var key core.RatingKey
		var monitor string
		n++
		return rows.Scan(&key, &monitor)
	}, AutoSlot))
	if n != 100 {
		t.Errorf("%d shows", n)
	}
}

// Three hundred shows and a night of releases: the names are read once, and only
// the seasons that rows are of are looked at.
func TestFedManyShows(t *testing.T) {
	w := newFedHousehold(t)
	for n := int64(1); n <= 300; n++ {
		w.keep(n, 1)
	}
	must(w.db.ExecContext(t.Context(), `UPDATE keep_seasons SET look_at=NULL,waits=?`, SeasonWaitsRelease)) // all were searched for
	for n := range 400 {
		w.brings(fmt.Sprint("e", n), fmt.Sprint("feed", n%4), fmt.Sprintf("Series.Number%d.S01E01.1080p.WEB.H264-GRP", 281+n), 0)
	}
	w.reads.titles, w.reads.rows = 0, 0
	w.told()
	// Once for the names of all, and once for each season that is looked at.
	if w.reads.titles != 300+20 || w.reads.rows != 20 || len(w.searches) != 0 {
		t.Errorf("%d titles, %d looks, %d searches", w.reads.titles, w.reads.rows, len(w.searches))
	}
	w.later(time.Minute)
	w.told()
	if w.reads.titles != 300+20 || w.reads.rows != 20 {
		t.Errorf("%d titles, %d looks after the same rows", w.reads.titles, w.reads.rows)
	}
}

// The offer says what the feed says of a release beside its name.
func TestFedPickSays(t *testing.T) {
	r := core.Release{Protocol: core.ProtocolTorrent, IndexerID: "s", ID: "r", InfoHash: fedHash("r"), Name: "Series.Number1.S01.FRENCH.1080p.WEB.H264-GRP", SourceLanguage: "fr", PubDate: testEpoch}
	r.Info = releaseparse.Parse(r.Name)
	r.Info.Languages = releaseparse.MergeStatedAudio(r.Info, []string{"fr", "de", "en"})
	if p := fedPick(r, Story{}); p.Language != "fr" || p.Audio != "german,english" || p.Posted != testEpoch.UnixMilli() {
		t.Errorf("%+v", p)
	}
	r.PubDate, r.Info.Languages = time.Time{}, releaseparse.Parse(r.Name).Languages
	if p := fedPick(r, Story{}); p.Audio != "" || p.Posted != 0 {
		t.Errorf("%+v of a feed that says nothing", p)
	}
}

// A season whose tries came to nothing in a row rests for a day, and takes what a feed brought
// meanwhile after that.
func TestSeasonAfterItsTriesTakesWhatIsNew(t *testing.T) {
	w := newFedHousehold(t)
	(&triesOf{n: 2}).of(w.s)
	w.ends = func(string) string { return "refused" }
	w.keep(1, 1)
	w.settles()
	for n := range 3 {
		w.brings(fmt.Sprint("e", n), "one", "Series.Number1.S01E01.1080p.WEB.H264-GRP", 9-n)
	}
	for range 5 {
		w.told()
		w.later(time.Minute)
	}
	if !slices.Equal(w.sent, []string{"e0", "e1"}) {
		t.Fatalf("sent %v", w.sent)
	}
	w.ends = func(string) string { return "" }
	w.later(23 * time.Hour)
	if w.told(); len(w.sent) != 2 {
		t.Errorf("before its day is over it sent %v", w.sent)
	}
	w.later(2 * time.Hour)
	if w.told(); !slices.Equal(w.sent, []string{"e0", "e1", "e2"}) || w.missing() != 0 {
		t.Errorf("then sent %v, %d missing", w.sent, w.missing())
	}
}

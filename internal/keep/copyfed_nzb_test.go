package keep

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// What a feed brings is told apart by what names it: a torrent by its hash, and an NZB, which has
// none, by what its indexer calls it. Two NZBs are never one release: what is said of one, or is
// offered or on its way, says nothing of the other.
func TestCopiesAreOfferedByTheirKey(t *testing.T) {
	nzb := func(what, source string, height int) core.Release {
		return core.Release{ID: what + "@" + source, IndexerID: source, Name: filmIn(height), GUID: what, NZBURL: "https://" + source + ".invalid/" + what, Protocol: core.ProtocolUsenet, Info: releaseparse.Parse(filmIn(height))}
	}
	torrent := core.Release{ID: "t", IndexerID: "one", Name: filmIn(2160), Protocol: core.ProtocolTorrent, InfoHash: fedHash("t")}
	a, b, elsewhere := nzb("a", "one", 2160), nzb("b", "one", 2160), nzb("a", "two", 2160)
	keys := map[string]bool{}
	for _, r := range []core.Release{torrent, a, b, elsewhere} {
		keys[keyOf(r)] = true
	}
	if len(keys) != 4 || !keys[fedHash("t")] || keyOf(core.Release{Protocol: core.ProtocolTorrent}) != "" {
		t.Fatalf("%v", keys)
	}
	for _, r := range []core.Release{torrent, a} {
		offered := Job{Kind: JobUpgrade, Status: JobFailed, CreatedAt: testEpoch, ResumeRelease: WithAnswer("", []Pick{FoundPick(r)}, false)}
		for _, o := range []core.Release{torrent, a, b, elsewhere} {
			want := time.Time{}
			if keyOf(o) == keyOf(r) {
				want = testEpoch.Add(upgradeDay)
			}
			if from, ok := mayOffer([]Job{offered}, FoundPick(o), testEpoch.Add(time.Hour)); !ok || !from.Equal(want) {
				t.Errorf("%s was offered: %s may be from %v, %t, want %v", r.ID, o.ID, from, ok, want)
			}
		}
	}
	// One is better by its name, and the other's name is not its own.
	w := newCopyHousehold(t)
	worse := nzb("b", "one", 720)
	rows := []core.Release{a, worse}
	named := map[string][]core.Release{}
	for _, r := range rows {
		named[keyOf(r)] = append(named[keyOf(r)], r)
	}
	held := HeldCopy{Copy: core.KeepCopy{Name: filmIn(1080)}}
	if good := must(w.seasons.betterRows(&core.Title{}, held, rows, named)); len(good) != 1 || good[0].ID != a.ID {
		t.Errorf("better are %+v", good)
	}
	coming := onTheWay{offered: map[string]map[core.RatingKey]bool{}}
	coming.note(coming.offered, keyOf(a), core.MovieKey(2))
	if !coming.comes(keyOf(a), core.MovieKey(1)) || coming.comes(keyOf(b), core.MovieKey(1)) {
		t.Error("one on its way is another")
	}
}

// A film that has its copy is offered the better NZBs of the feeds beside the torrents: of one
// quality one that is stored, then a torrent, then one to be downloaded. Room at an account is
// what torrents need, and NZBs go on without it. What can be had only later is offered beside
// something that can be had now, for the job to hold out for it, and alone it is not.
func TestCopyTakesTheBetterNZB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored []string
		set    func(*copyHousehold)
		rows   string // t is a torrent; with its height
		want   string
	}{
		{name: "a better one", rows: "a=2160", want: "a@one"},
		{name: "one as good", rows: "a=720"},
		{name: "two", rows: "a=2160 b=2160", want: "a@one b@one"},
		{name: "beside a torrent", rows: "a=2160 t=2160", want: "t a@one"},
		{name: "one is stored", stored: []string{"b"}, rows: "a=2160 t=2160 b=2160", want: "b@one t a@one"},
		{name: "a better one than the torrent", rows: "t=1080 a=2160", want: "a@one t"},
		{name: "no account", set: func(w *copyHousehold) { w.adds = false }, rows: "a=2160 t=2160", want: "a@one"},
		{name: "every account full", set: func(w *copyHousehold) { w.full(time.Hour) }, rows: "a=2160 t=2160", want: "t a@one"},
		{name: "every account full, and a lesser NZB", set: func(w *copyHousehold) { w.full(time.Hour) }, rows: "a=1080 t=2160", want: "t a@one"},
		{name: "no account can be read", set: func(w *copyHousehold) { w.seasons.Takers = func() []string { return []string{} } }, rows: "a=1080 t=2160", want: "a@one"},
		{name: "every account full, and no NZB", set: func(w *copyHousehold) { w.full(time.Hour) }, rows: "t=2160"},
		{name: "the indexer's day is over", set: func(w *copyHousehold) { w.closed(testEpoch.Add(100*24*time.Hour), false) }, rows: "a=2160 t=1080", want: "a@one t"},
		{name: "it is over, and there is nothing else", set: func(w *copyHousehold) { w.closed(testEpoch.Add(100*24*time.Hour), false) }, rows: "a=2160 b=1080"},
		{name: "it is over, and one is stored", stored: []string{"a"}, set: func(w *copyHousehold) { w.closed(testEpoch.Add(100*24*time.Hour), false) }, rows: "a=2160 t=2160", want: "a@one t"},
		{name: "it is over for those that nobody waits for", set: func(w *copyHousehold) { w.closed(testEpoch.Add(100*24*time.Hour), true) }, rows: "a=2160"},
		{name: "its limits leave nothing", set: func(w *copyHousehold) {
			w.seasons.Indexers = func(context.Context, bool) map[string]core.KeepIndexer {
				return map[string]core.KeepIndexer{"one": {Never: true}}
			}
		}, rows: "a=2160 t=2160", want: "t"},
		{name: "beside an older server", set: func(w *copyHousehold) {
			w.seasons.TitleNZBsKnown = func(context.Context) (bool, error) { return false, nil }
		}, rows: "a=2160 t=2160", want: "t"},
		{name: "without Usenet", set: func(w *copyHousehold) { w.seasons.NZBs = nil }, rows: "a=2160 t=2160", want: "t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCopyHousehold(t)
			w.usenet(tc.stored...)
			w.has(core.MovieKey(1), filmIn(720))
			w.work()
			if tc.set != nil {
				tc.set(w)
			}
			for row := range strings.FieldsSeq(tc.rows) {
				what, of, _ := strings.Cut(row, "=")
				height := must(strconv.Atoi(of))
				if what == "t" {
					w.brings(what, "one", filmIn(height), height)
				} else {
					w.posts(what, "one", filmIn(height), height)
				}
			}
			w.told()
			var want []string
			if tc.want != "" {
				want = []string{tc.want}
			}
			w.wants(tc.name, want...)
		})
	}
}

// An NZB that was offered in vain holds up no other for the day after it.
func TestCopyIsOfferedTheNextNZB(t *testing.T) {
	w := newCopyHousehold(t)
	w.usenet()
	w.has(core.MovieKey(1), filmIn(1080))
	w.work()
	w.posts("a", "one", filmIn(2160), 1)
	w.told()
	w.wants("first", "a@one")
	w.ends(func(*Job) {})
	w.later(time.Hour)
	w.posts("b", "one", filmIn(2160), 1)
	w.told()
	w.wants("then", "a@one", "b@one")
}

// What the indexer does not give out today is offered once it does, and a torrent once there is
// room, without a new row. Each NZB comes with the time when the feed listed it.
func TestCopyIsOfferedWhatComesLater(t *testing.T) {
	for _, nzb := range []bool{true, false} {
		w := newCopyHousehold(t)
		w.usenet()
		w.has(core.MovieKey(1), filmIn(1080))
		w.work()
		opens, listed := w.clock.db.Add(5*time.Hour), w.clock.db
		want := "t"
		if nzb {
			w.closed(opens, false)
			w.posts("a", "one", filmIn(2160), 1)
			want = "a@one"
		} else {
			w.full(5 * time.Hour)
			w.brings("t", "one", filmIn(2160), 1)
		}
		w.told()
		w.later(4 * time.Hour)
		w.work()
		w.wants("before")
		w.later(time.Hour)
		w.work()
		w.wants("then", want)
		if jobs, _ := w.upgrades(); nzb && len(jobs) == 1 {
			if picks, _ := jobs[0].Answer(); picks[0].Listed != listed.UnixMilli() {
				t.Errorf("listed at %d, want %d", picks[0].Listed, listed.UnixMilli())
			}
		}
	}
}

// A season that is in line for a torrent keeps a better copy waiting while an account takes adds.
// While all are full it waits for the account, and an NZB for the copy takes nothing from it.
func TestCopyBesideASeasonInLine(t *testing.T) {
	for _, full := range []bool{false, true} {
		w := newCopyHousehold(t)
		w.usenet()
		w.keep(2, 1)
		w.settles()
		w.has(core.MovieKey(1), filmIn(1080))
		lead := w.waiting(core.EpisodeKey(3, 1, 1), nil)
		w.exec(`UPDATE keep_jobs SET kind='season',due_at=NULL WHERE id=?`, lead.ID)
		for n := range seasonLeads {
			w.exec(`INSERT INTO keep_seasons(show_key,season,leads,look_at) VALUES(?,1,?,?)`, int64(core.ShowKey(int64(100+n))), fmt.Sprintf(`[{"job":%d}]`, lead.ID), ms(w.clock.db.Add(300*time.Hour)))
		}
		w.brings("e2", "one", "Series.Number2.S01E01.1080p.WEB.H264-GRP", 1)
		w.told()
		if is := w.waits(2, 1); is != SeasonWaitsLead {
			t.Fatalf("the season waits for %q", is)
		}
		if full {
			w.full(time.Hour)
		}
		w.posts("a", "one", filmIn(2160), 1)
		w.told()
		if full {
			w.wants("no room", "a@one")
		} else {
			w.wants("in line")
		}
	}
}

// A title that missed its copy and took a lesser release of what the feeds brought, because the
// best could not be had, is offered that once it can be, without a new row. One that took the best
// is offered nothing more.
func TestCopyComesAfterALesserOne(t *testing.T) {
	for _, tc := range []struct {
		took int // its height
		want string
	}{{1080, "a@one"}, {2160, ""}} {
		w := newCopyHousehold(t)
		w.usenet()
		film := w.waiting(core.MovieKey(1), nil)
		w.posts("a", "one", filmIn(2160), 2)
		w.posts("b", "one", filmIn(1080), 1)
		w.told()
		if got := w.gets(film); got != "a@one b@one" {
			t.Fatalf("offered %q", got)
		}
		j := must(w.s.Job(t.Context(), film.ID))
		if tc.took == 1080 {
			j = NoteAttempts(j, []Attempt{HeldNote("a@one", "", w.clock.db.Add(2*time.Hour))}, w.clock.db)
		}
		j.Status, j.Outcome, j.ResumeRelease = JobDone, "", ""
		must(w.s.UpdateJob(t.Context(), j))
		w.holds(must(w.s.Get(t.Context(), j.KeepID)), filmIn(tc.took))
		w.later(time.Hour)
		w.work()
		w.wants("while it is held")
		w.later(time.Hour)
		w.work()
		if tc.want == "" {
			w.wants("then")
		} else {
			w.wants("then", tc.want)
		}
	}
}

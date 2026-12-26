package keep

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// turnWorld is a kept show whose episodes the catalogue has, and a scripted
// season search.
type turnWorld struct {
	*showWorld
	svc    Service
	asked  [][]int // the episodes each search was ranked for
	answer core.SourceAnswer
	// offers is what a search finds for an episode; packs and singles by default.
	offers func(season, episode int) core.KeepReview
	on     map[string][]Place
}

func newTurnWorld(t *testing.T, seasons ...int) *turnWorld {
	t.Helper()
	w := &turnWorld{showWorld: newShowWorld(t, Policy{All: true}, seasons...)}
	w.exec(pinsTable)
	w.svc = wishes(w.s)
	w.svc.CatalogTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		for _, e := range w.list.Episodes {
			if e.Key == key {
				return &core.Title{Key: key, Type: core.TypeEpisode, IDs: e.IDs, ShowTitle: "Harbour", Season: e.Season, Episode: e.Episode, Released: e.AirDate}, nil
			}
		}
		return nil, core.ErrNotFound
	}
	w.svc.Season = func(t *core.Title) (int, bool) { return t.Season, t.Season > 0 }
	w.svc.HeldOn = func(context.Context) (map[string][]Place, bool) { return w.on, true }
	w.offers = func(season, n int) core.KeepReview {
		return core.KeepReview{Eligible: []core.Release{packRow(1, n, "Harbour.S01.1080p.WEB.H264-GRP"), singleRow(10+n, n)}, Steps: []int{2, 2}}
	}
	w.svc.ReviewSeason = handedOn(func(ctx context.Context, episodes []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		core.NoteSourceAnswer(ctx, w.answer, time.Time{})
		var numbers []int
		for _, e := range episodes {
			numbers = append(numbers, e.Title.Episode)
			r := w.offers(e.Title.Season, e.Title.Episode)
			r.Ranked = true
			out = append(out, core.KeepSeasonReview{KeepReview: r})
		}
		w.asked = append(w.asked, numbers)
		return out, nil
	})
	w.pass(50)
	return w
}

func (w *turnWorld) look(season int) (seasonState, seasonFacts) {
	w.t.Helper()
	st, f, _, err := w.s.lookAtSeason(w.t.Context(), seasonKey{w.show.TitleKey, season}, seasonMeans{adds: true})
	check(w.t, err)
	return st, f
}

func (w *turnWorld) search(season int) {
	w.t.Helper()
	st, f := w.look(season)
	var missing []MissingEpisode
	for _, e := range f.missing {
		missing = append(missing, MissingEpisode{e.KeepID, e.TitleKey, e.wait.Out, e.wait.Kept})
	}
	must(w.svc.SearchSeasonAuto(w.t.Context(), w.show.TitleKey, season, st.marks, missing))
}

func numbers(f seasonFacts) (out []int) {
	for _, e := range f.missing {
		out = append(out, e.number)
	}
	return out
}

// Whom a season misses.
func TestSeasonMissing(t *testing.T) {
	all := []int{1, 2, 3, 4}
	off := false
	for _, tc := range []struct {
		name   string
		change func(*turnWorld)
		want   []int
	}{
		{"all", func(*turnWorld) {}, all},
		{"a copy", func(w *turnWorld) { w.hold(sxe(1, 2)) }, []int{1, 3, 4}},
		{"a copy that was lost", func(w *turnWorld) { w.hold(sxe(1, 2)); w.exec(`UPDATE keep_bindings SET hold_id=NULL`) }, []int{1, 3, 4}},
		{"a job", func(w *turnWorld) { must(w.s.AddJob(w.t.Context(), Job{KeepID: w.find(sxe(1, 1)).ID, Kind: JobAdd})) }, []int{2, 3, 4}},
		{"a season's job", func(w *turnWorld) { w.season(Job{}) }, []int{2, 3, 4}},
		{"switched off", func(w *turnWorld) { w.choose(sxe(1, 4), choiceOff) }, []int{1, 2, 3}},
		{"nothing by itself", func(w *turnWorld) { w.change(ShowEdit{Auto: &off}) }, nil},
		{"stopped", func(w *turnWorld) { w.stop() }, nil},
		{"another season's", func(w *turnWorld) { w.change(ShowEdit{Policy: &Policy{Seasons: []int{2}}}) }, nil},
		{"a person's too", func(w *turnWorld) { w.person() }, all},
		{"a person's, with another profile", func(w *turnWorld) {
			w.exec(`UPDATE keep_titles SET profile='4K' WHERE id=?`, w.find(sxe(1, 3)).ID)
		}, []int{1, 2, 4}},
		{"another episode at its key", func(w *turnWorld) {
			w.exec(`UPDATE keep_bindings SET story='tmdb:9999' WHERE title_key=?`, sxe(1, 2))
		}, []int{1, 3, 4}},
	} {
		w := newTurnWorld(t, 4, 1)
		tc.change(w)
		if _, f := w.look(1); !slices.Equal(numbers(f), tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, numbers(f), tc.want)
		}
	}
}

// Since when an episode is out decides about its first search: at once if it was
// when the show was kept, a day later if it came out since.
func TestSeasonOut(t *testing.T) {
	w := newTurnWorld(t, 2)
	kept := w.clock.db
	w.exec(`UPDATE keep_reasons SET created_at=?`, ms(kept))
	due := func() (out []string) {
		_, f := w.look(1)
		for _, e := range f.missing {
			at, _ := e.wait.Next()
			out = append(out, fmt.Sprint(e.number, " ", at.Sub(kept)))
		}
		return out
	}
	if got := due(); !slices.Equal(got, []string{"1 0s", "2 0s"}) {
		t.Fatal(got)
	}
	const day = 24 * time.Hour
	w.clock.db = kept.Add(10 * day)
	w.clock.t = w.clock.db
	for n, at := range map[int]time.Time{3: kept.Add(9 * day), 4: {}} {
		w.list.Episodes = append(w.list.Episodes, core.ListedEpisode{Key: sxe(1, n), Season: 1, Episode: n, IDs: core.IDs{TMDB: int64(1000 + n)}, AirDate: at, Manual: at.IsZero()})
	}
	slices.SortFunc(w.list.Episodes, func(a, b core.ListedEpisode) int { return a.Episode - b.Episode })
	w.pass(50)
	if got := due(); !slices.Equal(got, []string{"1 0s", "2 0s", "3 240h0m0s", "4 264h0m0s"}) {
		t.Error(got)
	}
}

// The turn goes by the stored list with what a job needs, longer than a person
// can pick from it, and by none that was made for something else.
func TestSeasonOffers(t *testing.T) {
	w := newTurnWorld(t, 3)
	raw := "Harbour.S01.1080p.WEB.H264-GRP http://a.example/?apikey=1"
	w.offers = func(_, n int) core.KeepReview {
		p := packRow(1, n, raw)
		p.IndexerID, p.Private, p.SourceLanguage, p.Size = "ix", true, "de", 99
		return core.KeepReview{Eligible: []core.Release{singleRow(10+n, n), p}, Steps: []int{3, 2}}
	}
	w.on = map[string][]Place{hash(1): {{Account: "a", Finished: true}}}
	w.search(1)
	offers := func() (out []int) {
		_, f := w.look(1)
		for _, e := range f.missing {
			out = append(out, len(e.offers))
		}
		return out
	}
	_, f := w.look(1)
	if len(f.missing) != 3 || len(f.missing[1].offers) != 2 {
		t.Fatalf("%+v", f.missing)
	}
	single, pack := f.missing[1].offers[0], f.missing[1].offers[1]
	if single.pack || single.onAccount || single.step != 3 || single.pick.Content != hash(12) || !pack.pack || !pack.onAccount || pack.step != 2 {
		t.Errorf("%+v, %+v", single, pack)
	}
	if p := pack.pick; p.Name != raw || p.Source != "ix" || p.Content != hash(1) || !p.Private || p.Language != "de" || p.Size != 99 || p.Episode != "tmdb:1002" || p.Release != packRow(1, 2, raw).ID || !p.usable() {
		t.Errorf("%+v", p)
	}
	if l := must(w.svc.SeasonCandidates(t.Context(), actor(2, "sources.manage"), sxe(1, 2))); l.Eligible[1].Name != HiddenName || !l.Eligible[1].NameHidden {
		t.Errorf("a person is shown %+v", l.Eligible[1])
	}
	if !w.usable(f) {
		t.Error("no job can be made")
	}
	made := w.clock.db
	w.clock.db = made.Add(listFor - time.Millisecond)
	if got := offers(); !slices.Equal(got, []int{2, 2, 2}) {
		t.Errorf("later: %v", got)
	}
	w.clock.db = made.Add(listFor)
	if _, f := w.look(1); len(f.missing[1].offers) != 2 || !f.missing[1].offers[0].old || !f.missing[1].offers[1].old || f.missing[1].offers[1].onAccount {
		t.Errorf("too late: %+v", f.missing[1].offers)
	}
	w.clock.db = made
	// A list from before says no step of what the profile does not order: that is the lowest.
	w.exec(`UPDATE keep_season_candidates SET ranked=REPLACE(ranked,',"step":2','')`)
	if _, f := w.look(1); len(f.missing[1].offers) != 2 || f.missing[1].offers[1].step != math.MinInt || f.missing[1].offers[0].step != 3 {
		t.Errorf("a list from before: %+v", f.missing[1].offers)
	}
	w.exec(`UPDATE keep_bindings SET revision=revision+1 WHERE title_key=?`, sxe(1, 1))
	w.exec(`UPDATE keep_season_candidates SET ranked='{' WHERE title_key=?`, sxe(1, 3))
	if got := offers(); !slices.Equal(got, []int{0, 2, 0}) {
		t.Errorf("changed and unreadable: %v", got)
	}
}

// usable makes the job of the second episode's pack.
func (w *turnWorld) usable(f seasonFacts) bool {
	w.t.Helper()
	e := f.missing[1]
	_, err := w.start(e.Vacancy, e.offers[1].pick)
	check(w.t, err)
	w.exec(`DELETE FROM keep_jobs`)
	return err == nil
}

// A person who searches the season has ten minutes to pick. The turn's own
// search leaves nothing to wait for.
func TestSeasonLeftToPerson(t *testing.T) {
	w := newTurnWorld(t, 2)
	w.search(1)
	if _, f := w.look(1); f.person.After(f.now) {
		t.Errorf("its own: until %s", f.person)
	}
	must(w.svc.SearchSeason(t.Context(), actor(2, "sources.manage"), sxe(1, 1)))
	if _, f := w.look(1); !f.person.Equal(w.clock.db.Add(listForPerson)) || nextStep(f).String() != "wait 10m0s for person" {
		t.Errorf("a person's: until %s, %s", f.person, nextStep(f))
	}
}

// A show that is stopped and kept again is not searched at once again, for what
// was out at its last search.
func TestSeasonKeptAgain(t *testing.T) {
	w := newTurnWorld(t, 2)
	w.search(1)
	st, _ := w.look(1)
	if !st.searched.Equal(w.clock.db) {
		t.Fatalf("searched %s", st.searched)
	}
	must(w.s.writeSeason(t.Context(), st))
	searched := w.clock.db
	w.clock.db = w.clock.db.Add(time.Hour)
	w.clock.t = w.clock.db
	must(w.svc.UnkeepShow(t.Context(), keeper, w.show.TitleKey))
	w.pass(50)
	pruneAll(t, w.s)
	w.show = must(w.svc.KeepShow(t.Context(), keeper, w.show.TitleKey, nil))
	w.pass(50)
	_, f := w.look(1)
	if len(f.missing) != 2 {
		t.Fatalf("%+v", f.missing)
	}
	for _, e := range f.missing {
		if at, _ := e.wait.Next(); !at.Equal(searched.Add(3 * 24 * time.Hour)) {
			t.Errorf("episode %d is due at %s", e.number, at)
		}
	}
}

// The packs a show holds, for the seasons their names say.
func TestSeasonHeldPacks(t *testing.T) {
	w := newTurnWorld(t, 4, 2)
	bind := func(n int, key core.RatingKey, name string, by BoundBy) {
		h := must(w.s.PutHold(t.Context(), Hold{Protocol: core.ProtocolTorrent, ContentKey: hash(n), VaultKey: "v", Name: name}))
		check(t, w.s.PutRoute(t.Context(), Route{HoldID: h.ID, ProviderID: "rd", AccountFP: "a", ItemID: fmt.Sprint(n), Origin: OriginAdded, Status: RoutePresent, SeenAt: testEpoch}))
		k := w.find(key)
		check(t, w.s.Bind(t.Context(), Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: key, Revision: 1, HoldID: h.ID, BoundBy: by, FilePath: "f"}))
	}
	bind(1, sxe(1, 1), "Harbour.S01.1080p.WEB.H264-GRP", BoundByAdd)
	bind(2, sxe(1, 2), "Harbour.S01E02.1080p.WEB.H264-GRP", BoundByAdd)
	bind(3, sxe(1, 3), "Harbour.S01.2160p.WEB.H264-GRP", BoundByPick)
	bind(4, sxe(2, 1), "Harbour.S01-S02.1080p.WEB.H264-GRP", BoundByMatch)
	if _, f := w.look(1); !slices.Equal(f.held, []string{hash(4), hash(1)}) {
		t.Errorf("season 1: %v", f.held)
	}
	if _, f := w.look(2); !slices.Equal(f.held, []string{hash(4)}) {
		t.Errorf("season 2: %v", f.held)
	}
}

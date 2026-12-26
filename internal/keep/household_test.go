package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// furtherOf says what the household keeps beside the first version: films in 4K, and
// what is of a show in SD.
func furtherOf(key core.RatingKey) []Version {
	if key.Kind() == core.KindMovie {
		return []Version{{"uhd", "4K"}}
	}
	return []Version{{"small", "SD"}}
}

// Whoever begins to keep a title keeps it in the versions of the household, whatever the way,
// and each version is searched for. The profile that they have for it, or choose, is that of
// the first one. A title that is kept already stays in its own, whoever comes to it. While
// a server of an older version runs nothing is kept in fewer, and nobody notices that at a
// title that is kept.
func TestNewTitlesInVersions(t *testing.T) {
	episode, other := core.EpisodeKey(series.TMDB(), 1, 1), core.MovieKey(777)
	yes := func(key core.RatingKey, a RequestAnswer) func(*watchWorld) error {
		return func(w *watchWorld) error {
			w.ask(key, child)
			a.Yes = true
			return w.answer(key, a)
		}
	}
	listed := func(key core.RatingKey) func(*watchWorld) error {
		return func(w *watchWorld) error {
			if len(must(w.svc.Lists(t.Context(), keeper))) == 0 {
				must(w.svc.SwitchOnList(t.Context(), Principal{ID: child, Owner: true}, ListChoice{Source: watchlistOf(child)}))
			}
			w.add(child, key)
			if w.count(`SELECT COUNT(*) FROM keep_titles WHERE title_key=?`, key) == 0 {
				return ErrOlderServer // it waits
			}
			return nil
		}
	}
	for _, tc := range []struct {
		name string
		key  core.RatingKey
		keep func(*watchWorld) error
		want string
	}{
		{"a film", film, func(w *watchWorld) error { _, err := w.svc.Keep(t.Context(), keeper, film); return err }, "auto large, uhd 4K"},
		{"an episode by itself", episode, func(w *watchWorld) error { _, err := w.svc.Keep(t.Context(), keeper, episode); return err }, "auto large, small SD"},
		{"a show", series, func(w *watchWorld) error { _, err := w.svc.Keep(t.Context(), keeper, series); return err }, "auto large, small SD"},
		{"a show on its page", series, func(w *watchWorld) error { _, err := w.svc.PressShow(t.Context(), keeper, series, nil); return err }, "auto large, small SD"},
		{"a show with a profile", series, func(w *watchWorld) error {
			_, err := w.svc.PressShow(t.Context(), keeper, series, &ShowPress{Profile: new("chosen")})
			return err
		}, "auto chosen, small SD"},
		{"a request", film, yes(film, RequestAnswer{}), "auto small, uhd 4K"},
		{"a request with a profile", film, yes(film, RequestAnswer{Profile: "chosen"}), "auto chosen, uhd 4K"},
		{"a show that somebody asked for", series, yes(series, RequestAnswer{}), "auto small, small SD"},
		{"a film of a list", film, listed(film), "auto small, uhd 4K"},
		{"a show of a list", series, listed(series), "auto small, small SD"},
	} {
		w := newWatchWorld(t)
		w.leader.Waits = func(ctx context.Context) ([]int64, error) { return w.svc.ListsWait(ctx) }
		w.profile[keeper.ID], w.leader.InVersions = "large", func(ctx context.Context, k Keep, l List) Keep { return w.svc.InVersions(ctx, k, l) }
		w.svc.Episodes = func(context.Context, core.RatingKey) (core.EpisodeList, error) {
			return core.EpisodeList{Episodes: []core.ListedEpisode{{Key: episode, Season: 1, Episode: 1, AirDate: day(1)}}}, nil
		}
		older := true
		w.svc.VersionsKnown = func(context.Context) (bool, error) { return !older, nil }
		w.svc.Further = nil
		must(w.svc.Keep(t.Context(), keeper, other))
		w.svc.Further = furtherOf
		if err := tc.keep(w); !errors.Is(err, ErrOlderServer) || w.count(`SELECT COUNT(*) FROM keep_titles`) != 1 {
			t.Errorf("%s, with an older server: %v", tc.name, err)
		}
		if _, err := w.svc.Keep(t.Context(), Principal{ID: parent, Owner: true}, other); err != nil {
			t.Errorf("%s, kept before the versions, with an older server: %v", tc.name, err)
		}
		if older = false; strings.Contains(tc.name, "ask") || strings.Contains(tc.name, "request") {
			for _, q := range w.open() {
				a := RequestAnswer{Yes: true, Revision: q.Revision}
				if strings.Contains(tc.name, "profile") {
					a.Profile = "chosen"
				}
				check(t, w.svc.AnswerRequest(t.Context(), keeper, q.ID, a))
			}
		} else if strings.Contains(tc.name, "list") {
			w.turn()
		} else {
			check(t, tc.keep(w))
		}
		if got := versionsOf(t, w.s, tc.key); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
		if n, want := w.count(`SELECT COUNT(DISTINCT keep_id) FROM keep_jobs WHERE title_key=? AND status='queued'`, tc.key), 2; tc.key != series && n != want {
			t.Errorf("%s: %d versions are searched for", tc.name, n)
		}
		if chosen(t, w.s, tc.key) {
			t.Errorf("%s: as if somebody had chosen the versions", tc.name)
		}
		// Somebody else comes to it later, and the household has others by then.
		w.svc.Further = func(core.RatingKey) []Version { return []Version{{"new", "HD"}} }
		must(w.svc.Keep(t.Context(), Principal{ID: third, Owner: true}, tc.key))
		if got := versionsOf(t, w.s, tc.key); got != tc.want {
			t.Errorf("%s, when it was kept already: %s", tc.name, got)
		}
		if got := versionsOf(t, w.s, other); got != "auto large" {
			t.Errorf("%s: what was kept before is kept in %s", tc.name, got)
		}
	}
}

// householdWorld keeps n films and a show with two episodes, in the first version and in
// "uhd", and says for the second film which versions it has.
func householdWorld(t *testing.T, n int) (w *showWorld, films []core.RatingKey) {
	w = newShowWorld(t, Policy{All: true}, 2)
	w.pass(1)
	both := []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}
	ctx := t.Context()
	for i := range n {
		films = append(films, core.MovieKey(int64(100+i)))
		must(w.s.Add(ctx, Keep{TitleKey: films[i], Profile: "4K", Versions: both}, owner))
	}
	keptIn(t, w.s, films[1], append([]Version{{"small", "SD"}}, both...))
	check(t, w.s.tx(ctx, func(tx *sql.Tx) error {
		st := w.s.WithTx(tx)
		sh, err := st.lockShow(ctx, `id=?`, w.show.ID)
		if err != nil {
			return err
		}
		return st.changeShowVersions(ctx, sh, 0, func([]Version) []Version { return both })
	}))
	w.pass(1)
	return w, films
}

// A version that gets another profile stays the same one: all its rows have the new profile,
// also where somebody chose the versions, and nothing else changes. It is done once.
func TestVersionsFollowTheirProfile(t *testing.T) {
	w, films := householdWorld(t, householdPart+3)
	ctx := t.Context()
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "r", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1)}))
	uhd := versionRow(t, w.s, films[0], "uhd")
	check(t, w.s.Bind(ctx, Binding{KeepID: uhd.ID, KeepRevision: uhd.Revision, TitleKey: films[0], Revision: must(w.s.Bindings(ctx, uhd.ID))[0].Revision, HoldID: h.ID, FilePath: "f", BoundBy: BoundByMatch}))
	leader := w.s.AsLeader("", 0)
	check(t, leader.FollowVersions(ctx, []Version{{"uhd", "8K"}, {"other", "HD"}}, false))
	if got := versionsOf(t, w.s, sxe(1, 1)); got != "auto 4K, uhd 4K" {
		t.Errorf("before the show's pass its episode has %s", got)
	}
	w.pass(1)
	for i, key := range append(films, w.show.TitleKey, sxe(1, 1), sxe(1, 2)) {
		want := "auto 4K, uhd 8K"
		if i == 1 {
			want = "auto 4K, small SD, uhd 8K"
		}
		if got := versionsOf(t, w.s, key); got != want {
			t.Errorf("%d: %s", key, got)
		}
	}
	if b := must(w.s.Bindings(ctx, uhd.ID))[0]; b.HoldID != h.ID {
		t.Errorf("its copy went: %+v", b)
	}
	if !chosen(t, w.s, films[1]) || chosen(t, w.s, films[0]) {
		t.Error("whether somebody chose the versions is another thing now")
	}
	woken := 0
	defer leader.OnChange(func(context.Context) { woken++ })()
	check(t, leader.FollowVersions(ctx, []Version{{"uhd", "8K"}}, true))
	if woken != 0 {
		t.Errorf("done again, %d wakes", woken)
	}
}

// A version is taken from all that is kept in it, but for titles where somebody chose the
// versions. The episodes that only a show keeps go with it. A press that is cut off after a
// part goes on with the next one, and no copy leaves its account.
func TestLeaveVersion(t *testing.T) {
	w, films := householdWorld(t, householdPart+3)
	ctx, svc := t.Context(), Service{Store: w.s}
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 2), Profile: "4K"}, owner)) // also by itself now
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "r", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1)}))
	check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "i", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db}))
	uses := func(want ...VersionUse) {
		t.Helper()
		if got := must(svc.VersionUses(ctx, keeper)); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("kept in %+v, want %+v", got, want)
		}
	}
	n := len(films)
	small := VersionUse{ID: "small", Profile: "SD", Films: 1, Chosen: 1}
	uses(small, VersionUse{ID: "uhd", Profile: "4K", Films: n, Episodes: 1, Shows: 1, Chosen: 1})

	// The first part alone.
	parts := 0
	_, err := w.s.changeMany(ctx, manyTitles{begin: func(ctx context.Context, do func(*sql.Tx) error) error {
		if parts++; parts > 1 {
			return context.Canceled
		}
		return w.s.tx(ctx, do)
	}, by: 5, where: notChosenSQL, args: []any{"uhd"}, change: func([]Version) []Version { return []Version{{AutoSlot, "4K"}} }})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	w.s.Changed(ctx)
	left := must(svc.VersionUses(ctx, keeper))[1]
	if left.Films+left.Episodes+left.Shows >= n || left.Films == 1 {
		t.Errorf("after a part %+v", left)
	}
	must(svc.LeaveVersion(ctx, keeper, "uhd"))
	uses(small, VersionUse{ID: "uhd", Profile: "4K", Films: 1, Chosen: 1})
	w.pass(1)
	for i, key := range append(films, w.show.TitleKey, sxe(1, 1), sxe(1, 2)) {
		want := "auto 4K"
		if i == 1 {
			want = "auto 4K, small SD, uhd 4K"
		}
		if got := versionsOf(t, w.s, key); got != want {
			t.Errorf("%d: %s", key, got)
		}
	}
	if r := must(w.s.AllRoutes(ctx, h.ID)); len(r) != 1 || r[0].Status != RoutePresent {
		t.Errorf("on the account %+v", r)
	}
	if e := historyOf(t, w.s, films[2])[0]; e.Event != EventVersionOff || e.Version != "uhd" {
		t.Errorf("the history has %+v", e)
	}
	for id, want := range map[string]error{AutoSlot: ErrNotFound, "no name": ErrNotFound, "another": nil} {
		if _, err := svc.LeaveVersion(ctx, keeper, id); !errors.Is(err, want) {
			t.Errorf("%q: %v", id, err)
		}
	}
	if _, err := svc.LeaveVersion(ctx, actor(9, "sources.manage"), "small"); !errors.Is(err, ErrOwner) {
		t.Error("anybody can:", err)
	}
}

// While Keep is off no show has its pass, and the episodes that only a show keeps get the new
// profile of their version without it: else a profile that nobody wants could not be removed.
func TestVersionsFollowWhileKeepIsOff(t *testing.T) {
	w, _ := householdWorld(t, 2)
	check(t, w.s.AsLeader("", 0).FollowVersions(t.Context(), []Version{{"uhd", "8K"}}, true))
	for _, key := range []core.RatingKey{w.show.TitleKey, sxe(1, 1), sxe(1, 2)} {
		if got := versionsOf(t, w.s, key); got != "auto 4K, uhd 8K" {
			t.Errorf("%d: %s", key, got)
		}
	}
}

// Nobody can give the show and the film a version, or take one from them, for all titles,
// where somebody chose their versions. A show that gets nothing by itself is told apart.
func TestVersionsForAllLeaveWhatWasChosen(t *testing.T) {
	w, films := householdWorld(t, 3)
	ctx, svc := t.Context(), Service{Store: w.s}
	all := func(core.RatingKey) bool { return true }
	hd := Version{"hd", "HD"}
	w.exec(`UPDATE keep_titles SET monitor=REPLACE(monitor,'"auto":true','"auto":false') WHERE scope='show'`)
	if p := must(svc.PreviewVersion(ctx, keeper, hd, all)); p.Shows != 1 || p.NotAuto != 1 || p.Seasons+p.Episodes != 0 || p.Chosen != 1 {
		t.Errorf("a show without automatic: %+v", p)
	}
	keptIn(t, w.s, w.show.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	if p := must(svc.PreviewVersion(ctx, keeper, hd, all)); p.Shows != 0 || p.Chosen != 2 || p.Search.Films != 2 {
		t.Errorf("a show that was chosen: %+v", p)
	}
	must(svc.GiveVersion(ctx, keeper, hd, all))
	must(svc.LeaveVersion(ctx, keeper, "uhd"))
	for key, want := range map[core.RatingKey]string{films[0]: "auto 4K, hd HD", films[1]: "auto 4K, small SD, uhd 4K", w.show.TitleKey: "auto 4K, uhd 4K"} {
		if got := versionsOf(t, w.s, key); got != want {
			t.Errorf("%d: %s, want %s", key, got, want)
		}
	}
}

// A version that is taken away leaves the episodes that only a show keeps with their show, for
// with Keep off no pass takes it from them. What a press before left there is told, and taken
// by the next one.
func TestLeaveVersionTakesTheEpisodes(t *testing.T) {
	w, films := householdWorld(t, 2)
	ctx, svc := t.Context(), Service{Store: w.s}
	w.exec(`DELETE FROM keep_titles WHERE slot='uhd' AND version_of=?`, w.show.ID)
	uses := func() (out VersionUse) {
		for _, u := range must(svc.VersionUses(ctx, keeper)) {
			if u.ID == "uhd" {
				out = u
			}
		}
		return out
	}
	if u := uses(); u.Left != 2 || u.Shows+u.Episodes != 0 {
		t.Errorf("the episodes of a show without it: %+v", u)
	}
	check(t, svc.SetVersions(ctx, keeper, w.show.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}, nil))
	w.exec(`UPDATE keep_titles SET versions_set=0`)
	if u := uses(); u.Left != 0 || u.Shows != 1 {
		t.Errorf("of one with it: %+v", u)
	}
	must(svc.LeaveVersion(ctx, keeper, "uhd"))
	if u := uses(); u != (VersionUse{}) {
		t.Errorf("then: %+v", u)
	}
	for _, key := range []core.RatingKey{films[0], w.show.TitleKey, sxe(1, 1), sxe(1, 2)} {
		if got := versionsOf(t, w.s, key); got != "auto 4K" {
			t.Errorf("%d: %s", key, got)
		}
	}
}

// So it is for one show, and for shows that a person selects.
func TestAShowLeavesAVersionWithItsEpisodes(t *testing.T) {
	for name, leave := range map[string]func(Service, core.RatingKey) error{
		"one show": func(s Service, show core.RatingKey) error {
			return s.SetVersions(t.Context(), keeper, show, []Version{{ID: AutoSlot}}, nil)
		},
		"as the household has it": func(s Service, show core.RatingKey) error {
			return s.AsHousehold(t.Context(), keeper, show, func(func(string) bool) []Version { return nil }, nil)
		},
		"selected ones": func(s Service, show core.RatingKey) error {
			_, err := s.VersionForTitles(t.Context(), keeper, Version{ID: "uhd"}, false, []core.RatingKey{show})
			return err
		},
	} {
		w, films := householdWorld(t, 2)
		check(t, leave(Service{Store: w.s}, w.show.TitleKey))
		for key, want := range map[core.RatingKey]string{films[0]: "auto 4K, uhd 4K", w.show.TitleKey: "auto 4K", sxe(1, 1): "auto 4K", sxe(1, 2): "auto 4K"} {
			if got := versionsOf(t, w.s, key); got != want {
				t.Errorf("%s, %d: %s, want %s", name, key, got, want)
			}
		}
	}
}

// One show's press goes through its own episodes: what another one left is not its work.
func TestAShowLeavesTheEpisodesOfOthers(t *testing.T) {
	w, _ := householdWorld(t, 2)
	ctx := t.Context()
	other := core.EpisodeKey(8, 1, 1)
	left := must(w.s.Add(ctx, Keep{TitleKey: core.ShowKey(8), Scope: ScopeShow, Profile: "4K"}, keeper.reason()))
	must(w.s.Add(ctx, Keep{TitleKey: other, Profile: "4K", Versions: []Version{{AutoSlot, "4K"}, {"uhd", "4K"}}}, showReason(left.ID)))
	keptIn(t, w.s, w.show.TitleKey, []Version{{ID: AutoSlot}})
	for key, want := range map[core.RatingKey]string{sxe(1, 1): "auto 4K", other: "auto 4K, uhd 4K"} {
		if got := versionsOf(t, w.s, key); got != want {
			t.Errorf("%d: %s, want %s", key, got, want)
		}
	}
	must(Service{Store: w.s}.LeaveVersion(ctx, keeper, "uhd"))
	if got := versionsOf(t, w.s, other); got != "auto 4K" {
		t.Errorf("taken from all: %s", got)
	}
}

// A press ends after its time, and the next one goes on.
func TestVersionForAllTakesItsTime(t *testing.T) {
	w, films := householdWorld(t, 3*householdPart)
	ctx, svc := t.Context(), Service{Store: w.s}
	hd, all := Version{"hd", "HD"}, func(core.RatingKey) bool { return true }
	at := testEpoch
	w.s.now = func() time.Time { at = at.Add(time.Millisecond); return at }
	left := func() int { return must(svc.WithoutVersion(ctx, keeper, "hd", all)) }
	was := left()
	// Each part takes longer than a press.
	slow := func(do func() (bool, error)) bool {
		t.Helper()
		defer w.s.OnChange(func(context.Context) { at = at.Add(pressTime) })()
		return must(do())
	}
	for press := range 5 {
		more := slow(func() (bool, error) { return svc.GiveVersion(ctx, keeper, hd, all) })
		now := left()
		if was-now > householdPart+1 || now >= was {
			t.Fatalf("press %d: %d of %d are left", press, now, was)
		}
		if was = now; was == 0 {
			break
		} else if !more {
			t.Error("it does not say that there is more")
		}
	}
	if !slow(func() (bool, error) { return svc.LeaveVersion(ctx, keeper, "hd") }) {
		t.Error("that was all in one press")
	}
	if n := left(); n == 0 || n > householdPart+1 || was != 0 {
		t.Errorf("%d of %d after one press to take it", n, len(films))
	}
}

// The same goes for the episodes that only a show keeps: a press says that there is more until
// the last of them has lost what its show has.
func TestVersionForTitlesTakesItsTime(t *testing.T) {
	w, _ := householdWorld(t, 2)
	at := testEpoch
	w.s.now = func() time.Time { return at }
	defer w.s.OnChange(func(context.Context) { at = at.Add(pressTime) })() // as long as a press
	presses := 0
	for more := true; more && presses < 9; presses++ {
		did := must(Service{Store: w.s}.VersionForTitles(t.Context(), keeper, Version{ID: "uhd"}, false, []core.RatingKey{w.show.TitleKey}))
		more = did.More
		if has := versionsOf(t, w.s, sxe(1, 2)); did.Left != 0 || !more && has != "auto 4K" {
			t.Errorf("press %d: %+v, an episode is in %s", presses, did, has)
		}
	}
	if presses != 3 {
		t.Errorf("%d presses", presses)
	}
}

// To take a version away has no season searched anew, as one more or another profile has.
func TestOnlyMoreStartsOver(t *testing.T) {
	w, _ := householdWorld(t, 2)
	ctx := t.Context()
	searched := w.clock.db.Add(-time.Hour)
	for _, tc := range []struct {
		name string
		do   func() error
		anew bool
	}{
		{"one goes", func() error { _, err := Service{Store: w.s}.LeaveVersion(ctx, keeper, "uhd"); return err }, false},
		{"one comes", func() error {
			return Service{Store: w.s}.SetVersions(ctx, keeper, w.show.TitleKey, []Version{{AutoSlot, "4K"}, {"small", "SD"}}, nil)
		}, true},
		{"another profile", func() error { return w.s.FollowVersions(ctx, []Version{{"small", "HD"}}, false) }, true},
	} {
		w.exec(`UPDATE keep_seasons SET searched_at=?`, ms(searched))
		check(t, tc.do())
		if st := must(w.s.readSeason(ctx, seasonKey{w.show.TitleKey, 1})); st.searched.IsZero() != tc.anew {
			t.Errorf("%s: searched last at %v", tc.name, st.searched)
		}
	}
}

// A version is given to all that is kept without it, but for titles where somebody chose the
// versions. A press that is cut off after a part leaves whole titles with their search, and
// the next one goes on. The preview says what comes, and then what is left.
func TestGiveVersion(t *testing.T) {
	w := newWalkWorld(t)
	ctx, n := t.Context(), int64(householdPart+3)
	for i := range n {
		must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(100 + i), Profile: "HD"}, owner))
	}
	episode, had := core.EpisodeKey(7, 1, 1), core.MovieKey(101)
	must(w.s.Add(ctx, Keep{TitleKey: episode, Profile: "HD"}, owner))
	keptIn(t, w.s, core.MovieKey(100), []Version{{AutoSlot, "HD"}, {"small", "SD"}})
	must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(500), Profile: "HD", Versions: []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}}, owner))
	w.search([]WalkTitle{{Key: had}, {Key: core.MovieKey(500)}})
	w.svc.ListShares = func(context.Context, ...core.KeepAsker) ([]SourceShare, error) {
		return []SourceShare{{ID: "a", Name: "A", Day: 10}}, nil
	}
	uhd := Version{"uhd", "4K"}
	all := func(core.RatingKey) bool { return true }
	films := func(key core.RatingKey) bool { return key.Kind() == core.KindMovie }
	preview := func(gets func(core.RatingKey) bool) VersionPreview {
		t.Helper()
		return must(w.svc.PreviewVersion(ctx, keeper, uhd, gets))
	}
	if p := preview(all); p.Search.Films != int(n)-1 || p.Search.Episodes != 1 || p.Chosen != 1 || p.Shows != 0 || p.Search.Ahead != 2 || p.Search.Days(p.Search.Sources[0]) != (int(n)+2+9)/10 {
		t.Errorf("before %+v", p)
	}
	if p := preview(films); p.Search.Episodes != 0 || p.Search.Films != int(n)-1 {
		t.Errorf("for films %+v", p)
	}

	parts := 0
	_, err := w.s.changeMany(ctx, manyTitles{begin: func(ctx context.Context, do func(*sql.Tx) error) error {
		if parts++; parts > 1 {
			return context.Canceled
		}
		return w.s.tx(ctx, do)
	}, by: 1, where: mayGetSQL, args: []any{"uhd"}, search: true, change: func(now []Version) []Version { return append(now, uhd) }})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	got := w.count(`SELECT COUNT(*) FROM keep_titles WHERE slot='uhd' AND title_key<>` + fmt.Sprint(int64(core.MovieKey(500))))
	if left := preview(all).Search; got == 0 || got != int(n)-1-left.Films || w.list().Total != got+1 {
		t.Errorf("after a part %d have it, %+v is left, %+v", got, left, w.list())
	}
	must(w.svc.GiveVersion(ctx, keeper, uhd, films))
	if versionsOf(t, w.s, episode) != "auto HD" {
		t.Error("an episode got what is for films")
	}
	must(w.svc.GiveVersion(ctx, keeper, uhd, all))
	if p := preview(all); p.Search.Films+p.Search.Episodes != 0 || p.Chosen != 1 {
		t.Errorf("afterwards %+v", p)
	}
	for i := range n {
		want := "auto HD, uhd 4K"
		if i == 0 {
			want = "auto HD, small SD"
		}
		if got := versionsOf(t, w.s, core.MovieKey(100+i)); got != want {
			t.Errorf("film %d: %s", i, got)
		}
	}
	if versionsOf(t, w.s, episode) != "auto HD, uhd 4K" || chosen(t, w.s, episode) {
		t.Error("the episode has not got it, or as if somebody had chosen")
	}
	// What a person searches for is searched for whole.
	missing := func() int { return w.count(`SELECT COUNT(*) FROM keep_walk_titles WHERE missing<>0`) }
	if l := w.list(); l.Total != int(n)+1 || missing() != int(n)-1 {
		t.Errorf("%d are only for what misses, %+v", missing(), l)
	}
	was := missing()
	if w.search([]WalkTitle{{Key: episode}}); missing() != was-1 {
		t.Errorf("%d of %d after a person searched for one", missing(), was)
	}
	must(w.svc.GiveVersion(ctx, keeper, uhd, all))
	if missing() != was-1 {
		t.Error("done again it takes that back")
	}

	for name, tc := range map[string]struct {
		p    Principal
		v    Version
		want error
	}{
		"nobody of the house": {Principal{ID: 9}, uhd, ErrOwner}, "somebody for the sources": {actor(9, "sources.manage"), uhd, ErrOwner}, "the first one": {keeper, Version{AutoSlot, "4K"}, ErrNotFound},
		"no profile": {keeper, Version{"uhd", ""}, ErrNotFound}, "an older server": {keeper, uhd, ErrOlderServer},
	} {
		w.svc.VersionsKnown = func(context.Context) (bool, error) { return tc.want != ErrOlderServer, nil }
		if _, err := w.svc.GiveVersion(ctx, tc.p, tc.v, all); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := w.svc.PreviewVersion(ctx, tc.p, tc.v, all); !errors.Is(err, tc.want) {
			t.Errorf("%s, preview: %v", name, err)
		}
	}
}

// The turn of a title that got a version is for what misses a copy: nobody asked for a better
// one of the copy that is there.
func TestTurnForWhatMisses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		person bool // a person searches for the title too
		several,
		copied bool // the title is kept in the version, and that has its copy too
		want string
	}{
		{"a version without a copy", false, true, false, "uhd retry"},
		{"both have theirs", false, true, true, ""},
		{"the version is gone", false, false, false, ""},
		{"a person wants a better one", true, false, false, "auto upgrade"},
	} {
		w := newWalkWorld(t)
		ctx := t.Context()
		k, h := w.readyFilm(12, "p", "a")
		w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
		w.svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: core.KeepTargetBelow}, nil
		}
		must(w.svc.GiveVersion(ctx, keeper, Version{"uhd", "4K"}, func(core.RatingKey) bool { return true }))
		if n := w.count(`SELECT COUNT(*) FROM keep_jobs WHERE due_at IS NOT NULL`); n != 0 {
			t.Errorf("%s: %d jobs before its turn", tc.name, n)
		}
		if tc.copied {
			w.bind(versionRow(t, w.s, k.TitleKey, "uhd"), h, true)
		}
		if !tc.several {
			must(w.svc.LeaveVersion(ctx, keeper, "uhd"))
		}
		if tc.person {
			w.search([]WalkTitle{{Key: k.TitleKey}})
		}
		w.term()
		got := ""
		if j, ok, err := w.walks.Next(ctx); err != nil {
			t.Fatal(err)
		} else if ok {
			got = must(w.s.Get(ctx, j.KeepID)).Slot + " " + string(j.Kind)
		}
		if l := w.list(); got != tc.want || got == "" && (l.Passed[PassedCopied] != 1 || l.Ended.IsZero()) {
			t.Errorf("%s: %q, want %q, %+v", tc.name, got, tc.want, l)
		}
	}
}

// A show gets the version with its episodes, and its seasons are looked at at Keep's own pace,
// not by the list.
func TestGiveVersionToShows(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	ctx, svc := t.Context(), Service{Store: w.s}
	w.pass(1)
	uhd, all := Version{"uhd", "4K"}, func(core.RatingKey) bool { return true }
	if p := must(svc.PreviewVersion(ctx, keeper, uhd, all)); p.Shows != 1 || p.Seasons != 1 || p.Episodes != 2 || p.NotAuto != 0 || p.Search.Episodes != 0 {
		t.Errorf("before %+v", p)
	}
	must(svc.GiveVersion(ctx, keeper, uhd, all))
	w.pass(1)
	for _, key := range []core.RatingKey{w.show.TitleKey, sxe(1, 1), sxe(1, 2)} {
		if got := versionsOf(t, w.s, key); !strings.HasSuffix(got, ", uhd 4K") {
			t.Errorf("%d: %s", key, got)
		}
	}
	var listed int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_walk_titles`).Scan(&listed))
	if p := must(svc.PreviewVersion(ctx, keeper, uhd, all)); p.Shows+p.Seasons+listed != 0 {
		t.Errorf("afterwards %+v, %d in the list", p, listed)
	}
}

// Whoever adds something to a title whose turn in the list has begun has it searched for once
// more after that: the turn has not seen what it is for. What it has to do already is done
// once, and a title that waits for a source waits no longer.
func TestAddedToATurnThatBegan(t *testing.T) {
	give := func(w *walkWorld) {
		must(w.svc.GiveVersion(t.Context(), keeper, Version{"uhd", "4K"}, func(core.RatingKey) bool { return true }))
	}
	person := func(w *walkWorld) { w.search([]WalkTitle{{Key: core.MovieKey(12)}}) }
	for _, tc := range []struct {
		name           string
		before, during func(*walkWorld)
		silent         bool // no source answers in the turn
		want           string
		later          bool // another server leads from then on
	}{
		{"a version, while a person's search is at it", person, give, false, "auto upgrade, uhd retry", false},
		{"a version, and no source answers", person, give, true, "auto upgrade, uhd retry, auto upgrade", false},
		{"a version again, and no source answers", give, give, true, "uhd retry, uhd retry", false},
		{"a version, and another server leads then", person, give, false, "auto upgrade, uhd retry", true},
		{"a person, for every version, while it is searched for in one", give, person, false, "uhd retry, uhd retry, auto upgrade", false},
		{"a person, for every version, and no source answers", give, person, true, "uhd retry, uhd retry, auto upgrade", false},
		{"a version and then a person, while a person's search is at it", person, func(w *walkWorld) { give(w); person(w) }, false, "auto upgrade, uhd retry, auto upgrade", false},
		{"a person and then a version, while a person's search is at it", person, func(w *walkWorld) { person(w); give(w) }, false, "auto upgrade, uhd retry, auto upgrade", false},
		{"a person twice", person, person, false, "auto upgrade, auto upgrade", false},
		{"a version again", give, give, false, "uhd retry", false},
	} {
		w := newWalkWorld(t)
		ctx := t.Context()
		w.readyFilm(12, "p", "a")
		w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
		w.svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: core.KeepTargetBelow}, nil
		}
		tc.before(w)
		w.term()
		var got []string
		var at Job
		turn := func() bool {
			j, ok, err := w.walks.Next(ctx)
			check(t, err)
			if ok {
				at = must(w.s.Job(ctx, j.ID))
				got = append(got, must(w.s.Get(ctx, at.KeepID)).Slot+" "+string(at.Kind))
			}
			return ok
		}
		if !turn() {
			t.Fatalf("%s: no turn", tc.name)
		}
		tc.during(w)
		if tc.later {
			w.term()
		}
		for range 8 {
			if tc.silent {
				ctx, a := core.WithSourceAnswers(ctx)
				core.NoteSourceAnswer(ctx, core.SourceFailed, time.Time{})
				w.walks.Stepped(at, a, false, "")
				tc.silent = false
			} else {
				w.asked()
			}
			w.waits(at.KeepID, JobNoRelease, 12*time.Hour)
			if !turn() {
				if l := w.list(); !l.Ended.IsZero() {
					break
				}
				w.clock.db = w.clock.db.Add(time.Hour)
				turn()
			}
		}
		if l := w.list(); strings.Join(got, ", ") != tc.want || l.Ended.IsZero() || l.Left() != 0 {
			t.Errorf("%s: %q, want %s, %+v", tc.name, got, tc.want, l)
		}
	}
	// With sources that stay silent the title is passed over after as many turns, whatever was
	// added: a version, for which it is searched for whole again, or another search for that.
	for _, during := range []func(*walkWorld){give, person} {
		w := newWalkWorld(t)
		w.readyFilm(12, "p", "a")
		w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
		w.svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
			return core.KeepTarget{State: core.KeepTargetBelow}, nil
		}
		person(w)
		w.term()
		turns := 0
		for range 20 {
			j, ok, err := w.walks.Next(t.Context())
			if check(t, err); !ok {
				w.clock.db = w.clock.db.Add(7 * time.Hour)
				continue
			}
			if turns++; turns == 1 {
				during(w)
			}
			ctx, a := core.WithSourceAnswers(t.Context())
			core.NoteSourceAnswer(ctx, core.SourceFailed, time.Time{})
			w.walks.Stepped(j, a, false, "")
			w.exec(`UPDATE keep_jobs SET status='failed',outcome='no-release',due_at=NULL,revision=revision+1 WHERE status IN ('queued','running','waiting')`)
		}
		if l := w.list(); turns != 2+len(walkSilences) || l.Passed[PassedSilent] != 1 || l.Ended.IsZero() {
			t.Errorf("passed over after %d turns: %+v", turns, l)
		}
	}
	// Added after the title was read for its turn, and before that began.
	w := newWalkWorld(t)
	k, _ := w.readyFilm(12, "p", "a")
	w.exec(`UPDATE keep_jobs SET status='done',due_at=NULL`)
	check(t, w.s.tx(t.Context(), func(tx *sql.Tx) error { // only where it misses a copy
		_, _, err := w.s.WithTx(tx).growWalk(t.Context(), SearchMany, 1, w.clock.db, []WalkTitle{{Key: k.TitleKey}}, true)
		return err
	}))
	read := 0
	w.svc.Target = func(*core.Title, string, core.KeepCopy) (core.KeepTarget, error) {
		if read++; read == 1 {
			person(w)
		}
		return core.KeepTarget{State: core.KeepTargetBelow}, nil
	}
	w.term()
	if j, ok, err := w.walks.Next(t.Context()); err != nil || !ok || j.Kind != JobUpgrade {
		t.Errorf("a person while the turn begins: %+v %v, %+v", j, err, w.list())
	}
	// Added after a turn was refused, and before the title is passed over.
	w = newWalkWorld(t)
	w.readyFilm(12, "p", "a")
	person(w)
	next := must(w.s.walkTitle(t.Context(), SearchMany, false))
	give(w)
	check(t, w.s.endTurn(t.Context(), next, walkEnd{passed: PassedTarget}))
	if l := w.list(); l.Left() != 1 {
		t.Errorf("a version before the title is passed over: %+v", l)
	}

	w = newWalkWorld(t)
	titles := w.films(1, 2)
	w.search(titles)
	w.exec(`UPDATE keep_walk_titles SET due_at=?,silent=2`, ms(w.clock.db.Add(6*time.Hour)))
	give(w)
	if n := w.count(`SELECT COUNT(*) FROM keep_walk_titles WHERE due_at=1 AND silent=0 AND missing=0`); n != 2 {
		t.Errorf("%d of 2 wait no longer", n)
	}
}

// A list whose titles get a version that an older server does not know waits as a whole, also
// with a title that somebody keeps already, and goes on once that server is gone.
func TestListWaitsForAnOlderServer(t *testing.T) {
	w := newWatchWorld(t)
	w.leader.InVersions = func(ctx context.Context, k Keep, l List) Keep { return w.svc.InVersions(ctx, k, l) }
	w.leader.Waits = func(ctx context.Context) ([]int64, error) { return w.svc.ListsWait(ctx) }
	must(w.svc.Keep(t.Context(), keeper, film))
	known := false
	w.svc.Further, w.svc.VersionsKnown = furtherOf, func(context.Context) (bool, error) { return known, nil }
	must(w.svc.SwitchOnList(t.Context(), Principal{ID: child, Owner: true}, ListChoice{Source: watchlistOf(child)}))
	w.add(child, film)
	w.add(child, core.MovieKey(777))
	if kept, reasons := w.count(`SELECT COUNT(DISTINCT title_key) FROM keep_titles`), w.count(`SELECT COUNT(*) FROM keep_reasons WHERE reason='list'`); kept != 1 || reasons != 0 {
		t.Errorf("beside an older server %d titles are kept, %d for the list", kept, reasons)
	}
	known = true
	w.turn()
	if kept, reasons := w.count(`SELECT COUNT(DISTINCT title_key) FROM keep_titles`), w.count(`SELECT COUNT(*) FROM keep_reasons WHERE reason='list'`); kept != 2 || reasons != 2 {
		t.Errorf("once it is gone %d titles are kept, %d for the list", kept, reasons)
	}
}

// What goes over all titles with a version reads them in the order of their index, a part at a
// time, and never sorts what is left.
func TestHouseholdPlans(t *testing.T) {
	s, db, _ := newTestStore(t)
	k := deepHistory(t, s)
	keptIn(t, s, k.TitleKey, threeOf)
	for n := 1; n <= 40; n++ {
		keptShow(t, s, int64(n))
	}
	// So many titles are in two versions that a database which weighs what it reads goes by the index.
	must(db.ExecContext(t.Context(), `INSERT INTO keep_titles(title_key,slot,version_of,profile,created_at,updated_at)
 SELECT title_key,'uhd',id,'8K',0,0 FROM keep_titles WHERE version_of IS NULL AND scope='title' AND title_key<=10000`))
	must(db.ExecContext(t.Context(), `ANALYZE`))
	const index = "keep_titles_version"
	rows := []planRow{{"versions in use", index, versionUsesSQL, nil}}
	for name, where := range map[string]string{"take a version": notChosenSQL, "take it from the episodes of a show": leftInVersionSQL} {
		rows = append(rows, planRow{name + " in order", index, manyTitlesSQL(byVersionOf, where), []any{"uhd", 7}})
	}
	rows = append(rows, planRow{"take it from the episodes of one show in order", index, manyTitlesSQL(byVersionOf, leftOfShowSQL), []any{"uhd", "1", 7}})
	for _, off := range []bool{false, true} {
		where, args := otherProfilesSQL([]Version{{"uhd", "4K"}, {"small", "SD"}}, off)
		rows = append(rows, planRow{"follow profiles in order", index, manyTitlesSQL(byVersionOf, where), append(args, 7)})
	}
	rows = append(rows, planRow{"give a version in order", "INTEGER PRIMARY KEY|keep_titles_pkey", manyTitlesSQL(`q.id`, mayGetSQL), []any{"small", 7}})
	if store.DialectOf(db) == store.Postgres {
		// The plan for what is asked, and that for anything, which a connection may keep if it is no
		// dearer. The versions in use are read from all titles at once, each with its reasons. Taking
		// a version from titles has a plan for anything that is: it reads all titles of the version
		// that are left and sorts them, for each part of them. So it sorts as many rows as titles are
		// kept in that version, at most; what is asked is read in order.
		for _, q := range rows {
			own, whole := q.index[strings.LastIndex(q.index, "|")+1:], strings.NewReplacer()
			if q.query == versionUsesSQL {
				whole = strings.NewReplacer("Seq Scan on keep_reasons ", "", "Seq Scan on keep_bindings ", "")
			}
			for _, anything := range []bool{false, true} {
				plan := explain(t, db, q.query, q.args)
				if anything {
					plan = genericPlan(t, db, q.query)
				}
				sorts := strings.Contains(plan, "Sort") || strings.Contains(whole.Replace(plan), "Seq Scan on keep_")
				if !strings.Contains(plan, own) || strings.Contains(plan, "Aggregate") || sorts && !(anything && q.name == "take a version in order") {
					t.Errorf("%s, for anything %v:\n%s", q.name, anything, plan)
				}
			}
		}
		return
	}
	checkPlans(t, s, rows)
	// Whatever a statement asks of a title, or of its show, it finds by an index.
	for _, q := range rows[:len(rows)-1] {
		if plan := explain(t, db, q.query, q.args); strings.Contains(strings.ReplaceAll(plan, "SCAN r USING INDEX "+index, ""), "SCAN ") {
			t.Errorf("%s reads all titles for each:\n%s", q.name, plan)
		}
	}
}

// A person gives titles that they select a version, or takes it from them, whatever was
// chosen before, and it is their choice from then on: also at a title that has it already, and
// not at one that nobody keeps or that only its show does. It goes on where it was cut off,
// and no title loses its only version.
func TestVersionForTitles(t *testing.T) {
	w, films := householdWorld(t, householdPart+3)
	ctx, svc := t.Context(), Service{Store: w.s}
	alone, before, show, own := films[2], films[0], w.show.TitleKey, sxe(1, 1)
	keptIn(t, w.s, alone, []Version{{"uhd", "4K"}})
	count := func(query string) (n int) {
		t.Helper()
		check(t, w.db.QueryRowContext(ctx, query).Scan(&n))
		return n
	}
	hd, uhd := Version{"hd", "HD"}, Version{ID: "uhd"}
	selected := append(slices.Clone(films[1:]), show, own, core.MovieKey(9), core.MovieKey(9))
	is := func(name, first, second, single, series string, all bool) {
		t.Helper()
		for key, want := range map[core.RatingKey]string{before: "auto 4K, uhd 4K", films[1]: first, films[len(films)-1]: second, alone: single, show: series} {
			if got := versionsOf(t, w.s, key); got != want || chosen(t, w.s, key) != (key != before && all) {
				t.Errorf("%s: %d is kept in %s, want %s, chosen %t", name, key, got, want, chosen(t, w.s, key))
			}
		}
		w.pass(1)
		if got := versionsOf(t, w.s, own); got != strings.TrimSpace(series) || chosen(t, w.s, own) {
			t.Errorf("%s: the show's episode is kept in %s", name, got)
		}
	}
	if did, err := svc.VersionForTitles(ctx, keeper, hd, true, selected); did != (VersionWork{}) || err != nil {
		t.Errorf("%+v, %v", did, err)
	}
	is("given", "auto 4K, hd HD, small SD, uhd 4K", "auto 4K, hd HD, uhd 4K", "auto none, hd HD, uhd 4K", "auto 4K, hd HD, uhd 4K", true)
	if n := count(`SELECT COUNT(*) FROM keep_walk_titles WHERE missing=1`); n != len(films)-1 {
		t.Errorf("%d are searched for", n)
	}
	n := count(`SELECT COUNT(*) FROM keep_history`)
	if did, err := svc.VersionForTitles(ctx, keeper, hd, true, selected); did != (VersionWork{}) || err != nil || count(`SELECT COUNT(*) FROM keep_history`) != n {
		t.Errorf("again: %+v, %v", did, err)
	}
	// What is cut off is left, and only that is done by the next press.
	parts, half := 0, manyTitles{chosen: true, where: theseTitlesSQL + ` AND q.title_key<? AND ` + hasVersionSQL, args: []any{int64(films[len(films)-1]), "hd"}, change: without("hd")}
	half.begin = func(ctx context.Context, do func(*sql.Tx) error) error {
		if parts++; parts > 1 {
			return context.Canceled
		}
		return w.s.tx(ctx, do)
	}
	if _, err := w.s.changeMany(ctx, half); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	w.s.Changed(ctx)
	if did, err := svc.VersionForTitles(ctx, keeper, hd, false, selected); did != (VersionWork{}) || err != nil {
		t.Errorf("the rest: %+v, %v", did, err)
	}
	if did, err := svc.VersionForTitles(ctx, keeper, uhd, false, selected); did != (VersionWork{Only: 1}) || err != nil {
		t.Errorf("taken: %+v, %v", did, err)
	}
	is("taken", "auto 4K, small SD", "auto 4K", "auto none, uhd 4K", "auto 4K", true)
	for _, tc := range []struct {
		p    Principal
		v    Version
		give bool
		want error
	}{
		{actor(3, "sources.view"), hd, true, ErrForbidden},
		{keeper, Version{ID: "hd"}, true, ErrNotFound},
		{keeper, Version{AutoSlot, "HD"}, true, ErrNotFound},
		{keeper, Version{ID: AutoSlot}, false, ErrNotFound},
	} {
		if _, err := svc.VersionForTitles(ctx, tc.p, tc.v, tc.give, films); !errors.Is(err, tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	svc.VersionsKnown = func(context.Context) (bool, error) { return false, nil }
	if _, err := svc.VersionForTitles(ctx, keeper, hd, true, films); !errors.Is(err, ErrOlderServer) {
		t.Error("with an older server:", err)
	}
	if _, err := svc.VersionForTitles(ctx, keeper, hd, false, films); err != nil {
		t.Error("taken with an older server:", err)
	}
}

// An episode that somebody also keeps by itself gets the versions of its show that it lacks,
// with the show's pass, unless somebody chose its own. The show takes none from it and changes
// no profile, and a show in one version does nothing at all.
func TestShowGivesItsEpisodesVersions(t *testing.T) {
	first, uhd := Version{AutoSlot, "HD"}, Version{"uhd", "4K"}
	for _, tc := range []struct {
		name      string
		show, own []Version
		chosen    bool
		want      string
	}{
		{"a show with more", []Version{first, uhd}, []Version{first}, false, "auto HD, uhd 4K"},
		{"chosen, and a show with more", []Version{first, uhd}, []Version{first}, true, "auto HD"},
		{"a show with fewer", []Version{first, uhd}, []Version{first, uhd, {"small", "SD"}}, false, "auto HD, small SD, uhd 4K"},
		{"each with one of its own", []Version{first, uhd}, []Version{first, {"small", "SD"}}, false, "auto HD, small SD, uhd 4K"},
		{"another profile", []Version{first, uhd}, []Version{first, {"uhd", "8K"}}, false, "auto HD, uhd 8K"},
		{"a show without the first one", []Version{uhd}, []Version{first}, false, "auto HD, uhd 4K"},
		{"an episode without the first one", []Version{first, uhd}, []Version{uhd}, false, "auto HD, uhd 4K"},
		{"chosen without the first one", []Version{first, uhd}, []Version{uhd}, true, "auto none, uhd 4K"},
		{"a show in one version", []Version{first}, []Version{first, uhd}, false, "auto HD, uhd 4K"},
		{"both in one", []Version{first}, []Version{first}, false, "auto HD"},
	} {
		w := newShowWorld(t, Policy{All: true}, 2)
		ctx, svc := t.Context(), Service{Store: w.s}
		w.pass(1)
		must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "HD"}, keeper.reason()))
		check(t, svc.SetVersions(ctx, keeper, sxe(1, 1), tc.own, nil))
		if !tc.chosen {
			w.exec(`UPDATE keep_titles SET versions_set=0 WHERE title_key=?`, sxe(1, 1))
		}
		check(t, svc.SetVersions(ctx, keeper, w.show.TitleKey, tc.show, nil))
		w.pass(1)
		if got := versionsOf(t, w.s, sxe(1, 1)); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
		if used, done, err := w.s.ReconcileShow(ctx, w.show.ID, w.episodes, 9); used != 0 || !done || err != nil {
			t.Errorf("%s: another pass changes %d pages, done %t: %v", tc.name, used, done, err)
		}
	}
}

// An episode that is kept already when its show begins to be is given its versions too.
func TestAShowComesToAKeptEpisode(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 2)
	ctx, svc := t.Context(), Service{Store: w.s}
	must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "HD"}, keeper.reason()))
	check(t, svc.SetVersions(ctx, keeper, w.show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}, nil))
	for range 3 { // the show is still due after the pass that came to the episode
		if _, done, err := w.s.ReconcileShow(ctx, w.show.ID, w.episodes, 9); done {
			check(t, err)
			break
		}
	}
	for _, key := range []core.RatingKey{sxe(1, 1), sxe(1, 2)} {
		if got := versionsOf(t, w.s, key); got != "auto HD, uhd 4K" {
			t.Errorf("%d: %s", key, got)
		}
	}
	// Its way back to the household leaves it the show's.
	none := func(func(string) bool) []Version { return nil }
	check(t, svc.SetVersions(ctx, keeper, sxe(1, 1), []Version{{AutoSlot, "HD"}, {"uhd", "4K"}, {"small", "SD"}}, nil))
	check(t, svc.AsHousehold(ctx, keeper, sxe(1, 1), none, nil))
	if got := versionsOf(t, w.s, sxe(1, 1)); got != "auto HD, uhd 4K" {
		t.Errorf("as the household has it: %s", got)
	}
	check(t, svc.SetVersions(ctx, keeper, sxe(1, 1), []Version{{ID: AutoSlot}}, nil))
	check(t, svc.AsHousehold(ctx, keeper, sxe(1, 1), none, nil))
	w.pass(1)
	if got := versionsOf(t, w.s, sxe(1, 1)); got != "auto HD, uhd 4K" {
		t.Errorf("as the household has it, after the show's pass: %s", got)
	}
}

// A version that is taken from all titles stays at an episode whose show was chosen by hand to
// have it, as that would give it again, and such a one is told among the chosen ones.
func TestLeaveVersionOfAChosenShow(t *testing.T) {
	for _, chosen := range []bool{true, false} {
		w := newShowWorld(t, Policy{All: true}, 2)
		ctx, svc := t.Context(), Service{Store: w.s}
		w.pass(1)
		must(w.s.Add(ctx, Keep{TitleKey: sxe(1, 1), Profile: "HD"}, keeper.reason()))
		check(t, svc.SetVersions(ctx, keeper, w.show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}, nil))
		if !chosen {
			w.exec(`UPDATE keep_titles SET versions_set=0`)
		}
		w.pass(1)
		uses := must(svc.VersionUses(ctx, keeper))
		if want := (VersionUse{ID: "uhd", Profile: "4K", Episodes: 1, Shows: 1}); len(uses) != 1 || chosen && uses[0].Chosen != 2 || !chosen && uses[0] != want {
			t.Errorf("chosen %t: %+v", chosen, uses)
		}
		must(svc.LeaveVersion(ctx, keeper, "uhd"))
		if !chosen {
			w.pass(1)
		}
		want := map[bool]string{true: "auto HD, uhd 4K", false: "auto HD"}[chosen]
		for _, key := range []core.RatingKey{w.show.TitleKey, sxe(1, 1), sxe(1, 2)} {
			if got := versionsOf(t, w.s, key); got != want {
				t.Errorf("chosen %t, %d: %s, want %s", chosen, key, got, want)
			}
		}
	}
}

// What becomes of an episode in every state of its show, by the show's pass, by its way back to
// the household, and when the version is taken from all: one further version is as good as two.
// The way back takes nothing that the show has, and what a person picked in it stays.
func TestVersionsOfAnEpisodeAndItsShow(t *testing.T) {
	home, uhd := Version{AutoSlot, "HD"}, Version{"uhd", "4K"}
	h, u, both := []Version{home}, []Version{uhd}, []Version{home, uhd}
	for _, tc := range []struct {
		show, own  []Version // none of its own: only the show keeps it
		chosen     bool
		pass, back string // after the pass, and after the way back and another
		leave      string // when all lose uhd, after the pass, with a show that nobody chose it for
	}{
		{h, nil, false, "auto HD", "", "auto HD"},
		{h, h, false, "auto HD", "auto HD", "auto HD"},
		{h, u, false, "auto HD, uhd 4K", "auto HD", "auto HD"},
		{h, u, true, "auto none, uhd 4K", "auto HD", "auto none, uhd 4K"},
		{h, both, false, "auto HD, uhd 4K", "auto HD", "auto HD"},
		{h, both, true, "auto HD, uhd 4K", "auto HD", "auto HD, uhd 4K"},
		{u, nil, false, "auto none, uhd 4K", "", "auto none, uhd 4K"},
		{u, h, false, "auto HD, uhd 4K", "auto HD, uhd 4K", "auto HD"},
		{u, h, true, "auto HD", "auto HD, uhd 4K", "auto HD"},
		{u, u, false, "auto none, uhd 4K", "auto HD, uhd 4K", "auto none, uhd 4K"},
		{u, u, true, "auto none, uhd 4K", "auto HD, uhd 4K", "auto none, uhd 4K"},
		{u, both, false, "auto HD, uhd 4K", "auto HD, uhd 4K", "auto HD"},
		{u, both, true, "auto HD, uhd 4K", "auto HD, uhd 4K", "auto HD, uhd 4K"},
		{both, nil, false, "auto HD, uhd 4K", "", "auto HD"},
		{both, h, false, "auto HD, uhd 4K", "auto HD, uhd 4K", "auto HD"},
		{both, h, true, "auto HD", "auto HD, uhd 4K", "auto HD"},
		{both, u, false, "auto HD, uhd 4K", "auto HD, uhd 4K", "auto HD"},
		{both, u, true, "auto none, uhd 4K", "auto HD, uhd 4K", "auto none, uhd 4K"},
		{both, both, true, "auto HD, uhd 4K", "auto HD, uhd 4K", "auto HD, uhd 4K"},
	} {
		name := fmt.Sprintf("the show in %v, its episode in %v, chosen %t", tc.show, tc.own, tc.chosen)
		world := func() (*showWorld, Service, core.RatingKey) {
			w := newShowWorld(t, Policy{All: true}, 2)
			w.pass(1)
			keptIn(t, w.s, w.show.TitleKey, tc.show)
			if tc.own != nil {
				must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 1), Profile: "HD"}, keeper.reason()))
				keptIn(t, w.s, sxe(1, 1), tc.own)
				if !tc.chosen {
					w.exec(`UPDATE keep_titles SET versions_set=0 WHERE title_key=?`, sxe(1, 1))
				}
			}
			w.pass(1)
			if got := versionsOf(t, w.s, sxe(1, 1)); got != tc.pass {
				t.Errorf("%s: after the pass %s, want %s", name, got, tc.pass)
			}
			if used, done, err := w.s.ReconcileShow(t.Context(), w.show.ID, w.episodes, 9); used != 0 || !done || err != nil {
				t.Errorf("%s: another pass changes %d pages, done %t: %v", name, used, done, err)
			}
			return w, Service{Store: w.s}, sxe(1, 1)
		}
		none := func(func(string) bool) []Version { return nil }
		w, svc, episode := world()
		ctx := t.Context()
		var picked Keep
		stays := strings.Contains(tc.pass, "uhd") && strings.Contains(tc.back, "uhd")
		if stays {
			hold := must(w.s.PutHold(ctx, Hold{ReleaseID: "r", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1)}))
			picked = versionRow(t, w.s, episode, "uhd")
			check(t, w.s.Bind(ctx, Binding{KeepID: picked.ID, KeepRevision: picked.Revision, TitleKey: episode, Revision: must(w.s.Bindings(ctx, picked.ID))[0].Revision, HoldID: hold.ID, FilePath: "f", BoundBy: BoundByPick}))
		}
		if got := must(svc.VersionsOf(ctx, keeper, episode)).Show; (got == nil) != justFirst(tc.show) {
			t.Errorf("%s: the show is told to be in %v", name, got)
		}
		w.exec(`UPDATE keep_titles SET look_at=NULL WHERE scope='show'`)
		if err := svc.AsHousehold(ctx, keeper, episode, none, nil); errors.Is(err, ErrNotEligible) != (tc.back == "") {
			t.Errorf("%s: the way back: %v", name, err)
		}
		if tc.back != "" {
			due := 0
			check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_titles WHERE scope='show' AND look_at IS NOT NULL`).Scan(&due))
			if (due == 0) != justFirst(tc.show) {
				t.Errorf("%s: %d shows are looked at after the way back", name, due)
			}
			w.pass(1)
			if got := versionsOf(t, w.s, episode); got != tc.back {
				t.Errorf("%s: after the way back %s, want %s", name, got, tc.back)
			}
		}
		if stays {
			if row := versionRow(t, w.s, episode, "uhd"); row.ID != picked.ID || must(w.s.Bindings(ctx, row.ID))[0].BoundBy != BoundByPick {
				t.Errorf("%s: the pick is gone", name)
			}
		}

		w, svc, episode = world()
		w.exec(`UPDATE keep_titles SET versions_set=0 WHERE scope='show'`)
		if more := must(svc.LeaveVersion(ctx, keeper, "uhd")); more {
			t.Errorf("%s: it says that there is more", name)
		}
		if got := versionsOf(t, w.s, episode); got != tc.leave {
			t.Errorf("%s: when uhd is taken from all %s, want %s", name, got, tc.leave)
		}
		// Whatever still has it is told why.
		for _, u := range must(svc.VersionUses(ctx, keeper)) {
			if u.Films+u.Episodes+u.Shows != u.Chosen+u.Only || u.Left != 0 {
				t.Errorf("%s: then %+v", name, u)
			}
		}
	}
}

// What a press may do is decided when nobody else can change the title: one that comes in
// between is neither undone, nor does it make room for a version that may not come.
func TestVersionsPressedAtOnce(t *testing.T) {
	both, first := []Version{{AutoSlot, "HD"}, {"uhd", "4K"}}, []Version{{AutoSlot, "HD"}}
	refused := errors.New("not as it was")
	for _, key := range []core.RatingKey{core.MovieKey(1), core.ShowKey(showNumber)} {
		for _, back := range []bool{false, true} {
			for _, same := range []bool{true, false} { // the press asks whether the title is as it was
				s := fixedStore(store.OpenTest(t))
				ctx, svc := t.Context(), Service{Store: s, VersionsKnown: func(context.Context) (bool, error) { return false, nil }}
				must(s.Add(ctx, Keep{TitleKey: key, Scope: scopeOf(key), Profile: "HD"}, owner))
				keptIn(t, s, key, both)
				asked := 0
				may := func(now, _ []Version) error {
					if asked++; asked == 1 {
						keptIn(t, s, key, first) // somebody else, after the first look
					} else if same && len(now) != 2 {
						return refused
					}
					return nil
				}
				var err error
				if back {
					err = svc.AsHousehold(ctx, keeper, key, func(func(string) bool) []Version { return both[1:] }, may)
				} else {
					err = svc.SetVersions(ctx, keeper, key, both, may)
				}
				want := map[bool]error{true: refused, false: ErrOlderServer}[same]
				if got := versionsOf(t, s, key); got != "auto HD" || !errors.Is(err, want) {
					t.Errorf("%d, back %t: %s, %v, want %v", key, back, got, err, want)
				}
			}
		}
	}
}

// Between the reading of a pass and its page somebody can choose the versions of an episode, or
// let it go: the show gives it nothing then beside what it has.
func TestGiveLackingAsksAgain(t *testing.T) {
	for name, between := range map[string]func(w *showWorld){
		"nobody comes": func(*showWorld) {},
		"it is chosen": func(w *showWorld) { keptIn(t, w.s, sxe(1, 1), []Version{{AutoSlot, "HD"}}) },
		"it is let go": func(w *showWorld) {
			w.exec(`DELETE FROM keep_reasons WHERE reason<>'monitor' AND keep_id=(SELECT id FROM keep_titles WHERE title_key=? AND slot='auto')`, sxe(1, 1))
		},
	} {
		w := newShowWorld(t, Policy{All: true}, 2)
		w.pass(1)
		k := must(w.s.Add(t.Context(), Keep{TitleKey: sxe(1, 1), Profile: "HD"}, keeper.reason()))
		keptIn(t, w.s, w.show.TitleKey, []Version{{AutoSlot, "HD"}, {"uhd", "4K"}})
		sh := must(w.s.readShow(t.Context(), w.show.ID))
		between(w)
		check(t, w.s.tx(t.Context(), func(tx *sql.Tx) error {
			return w.s.WithTx(tx).giveLacking(t.Context(), sh, []int64{k.ID})
		}))
		want := "auto HD"
		if name == "nobody comes" {
			want = "auto HD, uhd 4K"
		}
		if got := versionsOf(t, w.s, sxe(1, 1)); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

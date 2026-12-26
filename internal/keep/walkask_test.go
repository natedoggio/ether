package keep

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a person names becomes titles for the list: a show its seasons, a season itself,
// specials one by one, and no episode beside its season. The preview counts them, and
// says what the list would pass over.
func TestWhatIsSearchedFor(t *testing.T) {
	h := newHousehold(t)
	h.airs(1, 0, 1, day(1))
	h.keep(1, 2, 2)
	h.keep(2, 1)
	h.days(12)
	if n := h.missing(); n != 0 {
		t.Fatalf("%d have no copy", n)
	}
	person := actor(1, "sources.manage")
	h.svc.StoredTitle = h.svc.CatalogTitle
	film := must(h.svc.Keep(t.Context(), person, core.MovieKey(9))).TitleKey
	must(h.svc.Keep(t.Context(), person, core.EpisodeKey(1, 1, 1)))
	must(h.svc.Keep(t.Context(), person, core.EpisodeKey(1, 0, 1)))
	show, other := core.ShowKey(1), core.ShowKey(2)
	// The second season misses an episode: it is searched whatever its other copy is.
	must(h.db.ExecContext(t.Context(), `UPDATE keep_bindings SET hold_id=NULL WHERE title_key=?`, int64(core.EpisodeKey(1, 2, 1))))
	must(h.db.ExecContext(t.Context(), `UPDATE keep_bindings SET bound_by='pick' WHERE title_key=?`, int64(core.EpisodeKey(2, 1, 1))))
	target := map[int]core.KeepTargetState{}
	h.svc.Target = func(title *core.Title, _ string, _ core.KeepCopy) (core.KeepTarget, error) {
		return core.KeepTarget{State: cmp.Or(target[title.Episode], core.KeepTargetReached)}, nil
	}
	special := core.EpisodeKey(1, 0, 1)
	for _, tc := range []struct {
		name   string
		of     []core.RatingKey
		want   []WalkTitle
		target map[int]core.KeepTargetState
		passed map[Passed]int
		gone   int
	}{
		{"a film", []core.RatingKey{film}, []WalkTitle{{film, 0}}, nil, nil, 0},
		{"a show", []core.RatingKey{show}, []WalkTitle{{special, 0}, {show, 1}, {show, 2}}, nil, map[Passed]int{PassedTarget: 1}, 0},
		{"a show with one copy that can be better", []core.RatingKey{show}, []WalkTitle{{special, 0}, {show, 1}, {show, 2}}, map[int]core.KeepTargetState{2: core.KeepTargetBelow}, nil, 0},
		{"a season", []core.RatingKey{core.SeasonKey(1, 2)}, []WalkTitle{{show, 2}}, nil, nil, 0},
		{"a season and its show", []core.RatingKey{core.SeasonKey(1, 2), show}, []WalkTitle{{special, 0}, {show, 1}, {show, 2}}, nil, map[Passed]int{PassedTarget: 1}, 0},
		{"an episode by itself", []core.RatingKey{core.EpisodeKey(1, 1, 1)}, []WalkTitle{{core.EpisodeKey(1, 1, 1), 0}}, nil, map[Passed]int{PassedTarget: 1}, 0},
		{"an episode and its season", []core.RatingKey{core.EpisodeKey(1, 1, 1), core.SeasonKey(1, 1)}, []WalkTitle{{show, 1}}, nil, map[Passed]int{PassedTarget: 1}, 0},
		{"copies that a person chose", []core.RatingKey{other}, []WalkTitle{{other, 1}}, nil, map[Passed]int{PassedChosen: 1}, 0},
		{"what is not kept", []core.RatingKey{core.MovieKey(77), film, film}, []WalkTitle{{film, 0}}, nil, nil, 1},
	} {
		target = tc.target
		asked, gone, _, err := h.svc.asked(t.Context(), SearchFor{Titles: tc.of}, time.Time{})
		check(t, err)
		var got []WalkTitle
		for _, a := range asked {
			got = append(got, a.WalkTitle)
		}
		if slices.SortFunc(got, func(a, b WalkTitle) int { return cmp.Or(-cmp.Compare(a.Key, b.Key), cmp.Compare(a.Season, b.Season)) }); !slices.Equal(got, tc.want) || gone != tc.gone {
			t.Errorf("%s: %v, %d not kept", tc.name, got, gone)
		}
		p := must(h.svc.PreviewSearch(t.Context(), person, SearchFor{Titles: tc.of}))
		if p.Films+p.Episodes+p.Seasons != len(tc.want) || !maps.Equal(p.Passed, tc.passed) && len(p.Passed)+len(tc.passed) > 0 || p.Searches() != len(tc.want)-sumOf(tc.passed) {
			t.Errorf("%s: preview %+v", tc.name, p)
		}
	}
	// The preview has a time for all that it reads: what it did not come to is not read.
	late, _, unread, err := h.svc.asked(t.Context(), SearchFor{Titles: []core.RatingKey{show, other, film}}, time.Now().Add(-time.Second))
	if check(t, err); len(late) != 0 || unread != 3 {
		t.Errorf("after its time: %v, %d not read", late, unread)
	}
	// Without a source of torrents nobody would take what is found for a season.
	h.sources(func() bool { return false })
	if p := must(h.svc.PreviewSearch(t.Context(), person, SearchFor{Titles: []core.RatingKey{show}})); p.Seasons != 1 || p.Episodes != 2 || p.Searches() != 2 {
		t.Errorf("a season that goes by episodes: preview %+v", p)
	}
	h.sources(func() bool { return true })
	// A title is one, in however many versions: with one that misses its copy it is searched.
	h.versions(must(h.s.Find(t.Context(), other, ScopeShow, AutoSlot)), Version{ID: AutoSlot, Profile: "HD"}, Version{ID: "uhd", Profile: "4K"})
	if p := must(h.svc.PreviewSearch(t.Context(), person, SearchFor{Titles: []core.RatingKey{other}})); p.Seasons != 1 || p.Searches() != 1 {
		t.Errorf("a further version without a copy: preview %+v", p)
	}
	// A filter is all that the list has for it, however much that is.
	nameTables(t, h.db)
	n := 0
	for i := range int64(300) {
		k := must(h.svc.Keep(t.Context(), person, core.MovieKey(1000+i)))
		status := StatusReady
		if n++; n%2 == 0 {
			status = []ListStatus{StatusWaiting, StatusProblem, StatusLooking, StatusDownloading}[n/2%4]
		}
		must(h.db.ExecContext(t.Context(), `INSERT INTO keep_list(keep_id,status,search) VALUES(?,?,?) ON CONFLICT(keep_id) DO UPDATE SET status=excluded.status,search=excluded.search`, k.ID, status, fmt.Sprint("film ", i)))
	}
	must(h.db.ExecContext(t.Context(), `UPDATE keep_list_reads SET done=asked`))
	for _, tc := range []struct {
		q, status string
		want      int
	}{{"film", "", 300}, {"film", "ready", 150}, {"film", "missing", 113}, {"299", "", 1}, {"none", "", 0}} {
		q := must(NewListQuery(tc.q, tc.status, "", "", false))
		asked, _, _, err := h.svc.asked(t.Context(), SearchFor{Query: &q}, time.Time{})
		check(t, err)
		if len(asked) != tc.want {
			t.Errorf("%q, %q: %d titles, want %d", tc.q, tc.status, len(asked), tc.want)
		}
	}
}

// A show has one row on the kept list. Whatever finds that row finds the show's seasons,
// and of a show that misses something those that do.
func TestFilterFindsSeasons(t *testing.T) {
	l := newListedShow(t, Policy{All: true}, 2, 1)
	l.pass(20)
	svc := Service{Store: l.s}
	want := func(when, status string, seasons ...int) {
		t.Helper()
		check(t, l.worker.read(t.Context(), l.s))
		q := must(NewListQuery("harbour", status, "", "", false))
		asked, _, _, err := svc.asked(t.Context(), SearchFor{Query: &q}, time.Time{})
		check(t, err)
		var got []WalkTitle
		for _, a := range asked {
			got = append(got, a.WalkTitle)
		}
		var of []WalkTitle
		for _, n := range seasons {
			of = append(of, WalkTitle{l.show.TitleKey, n})
		}
		if !slices.Equal(got, of) {
			t.Errorf("%s, %q: %v, want %v", when, status, got, of)
		}
	}
	want("nothing is there", "missing", 1, 2)
	want("nothing is there", "ready")
	l.copied(RoutePresent, sxe(1, 1), sxe(1, 2))
	want("the first season is there", "missing", 2)
	want("the first season is there", "", 1, 2)
	l.copied(RoutePresent, sxe(2, 1))
	want("all is there", "missing")
	want("all is there", "ready", 1, 2)
}

func sumOf(of map[Passed]int) (n int) {
	for _, i := range of {
		n += i
	}
	return n
}

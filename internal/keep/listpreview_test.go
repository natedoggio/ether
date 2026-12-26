package keep

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func nothingMissing(context.Context) ([]ListNeed, error) { return nil, nil }

// A list is not switched on while something is missing or nobody can say; one that is
// on can always be changed and switched off.
func TestListNeeds(t *testing.T) {
	w := newListsWorld(t, ListChoice{}, core.MovieKey(1))
	failed := errors.New("failed")
	for _, c := range []struct {
		name  string
		needs func(context.Context) ([]ListNeed, error)
		want  error
	}{
		{"nobody says", nil, ErrListsNotReady},
		{"no feed", func(context.Context) ([]ListNeed, error) { return []ListNeed{ListNeedFeed}, nil }, ErrListsNotReady},
		{"a failed answer", func(context.Context) ([]ListNeed, error) { return nil, failed }, failed},
		{"nothing", nothingMissing, nil},
	} {
		w.svc.ListNeeds = c.needs
		if _, err := w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "b:" + c.name}); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if _, err := w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1", First: 3}); err != nil {
			t.Errorf("%s, a list that is on: %v", c.name, err)
		}
	}
	w.svc.ListNeeds = nil
	check(t, w.svc.SwitchOffList(t.Context(), keeper, w.list.ID))
}

// Whoever saw a preview does not say yes to a list that grew suddenly since.
func TestListGrewSincePreview(t *testing.T) {
	w := newListsWorld(t, ListChoice{})
	var has []core.RatingKey
	w.svc.ReadSource = func(context.Context, string) (ListReading, error) { return ListReading{Titles: has}, nil }
	for i := range 130 {
		has = append(has, core.MovieKey(int64(i+1)))
	}
	for _, c := range []struct {
		seen int
		want error
	}{{130, nil}, {110, nil}, {100, ErrListChanged}, {200, nil}, {0, ErrListChanged}} {
		if _, err := w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1", Seen: &c.seen}); !errors.Is(err, c.want) {
			t.Errorf("%d seen: %v", c.seen, err)
		}
	}
	w.svc.ReadSource = func(context.Context, string) (ListReading, error) { return ListReading{}, core.ErrNotFound }
	if _, err := w.svc.SwitchOnList(t.Context(), keeper, ListChoice{Source: "a:1", Seen: new(int)}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("a source that cannot be read: %v", err)
	}
}

func TestPreviewList(t *testing.T) {
	ctx := t.Context()
	w := newListsWorld(t, ListChoice{})
	must(w.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS catalog_titles(key BIGINT PRIMARY KEY, type TEXT NOT NULL DEFAULT 'movie', show_key BIGINT NOT NULL DEFAULT 0)`))
	now := must(w.s.DatabaseTime(ctx))
	past, soon := now.AddDate(-1, 0, 0), now.AddDate(0, 1, 0)
	show := func(n int64, listed bool) core.EpisodeList {
		l := core.EpisodeList{Show: core.ShowKey(n), Listed: listed}
		for season := 0; season <= 3; season++ {
			l.Seasons = append(l.Seasons, core.ListedSeason{Season: season, Count: 4, Whole: season != 3})
			for e := 1; e <= 4 && (season < 3 || e <= 2); e++ {
				at := past
				if season == 3 && e == 2 {
					at = soon
				}
				l.Episodes = append(l.Episodes, core.ListedEpisode{Key: core.EpisodeKey(n, season, e), Season: season, Episode: e, AirDate: at})
			}
		}
		return l
	}
	lists := map[core.RatingKey]core.EpisodeList{core.ShowKey(21): show(21, true), core.ShowKey(22): show(22, false),
		core.ShowKey(23): {Show: core.ShowKey(23)}, core.ShowKey(24): show(24, true)}
	w.svc.Episodes = func(_ context.Context, key core.RatingKey) (core.EpisodeList, error) {
		if l, ok := lists[key]; ok {
			return l, nil
		}
		return core.EpisodeList{}, core.ErrNotFound
	}
	future, undated := core.MovieKey(5), core.MovieKey(6)
	held, wanted, open, cinema := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4)
	in := []core.RatingKey{held, core.ShowKey(21), core.ShowKey(21), wanted, open, core.SeasonKey(21, 1), core.ShowKey(22), cinema, core.ShowKey(23), core.ShowKey(24), core.ShowKey(25)}
	w.svc.ReadSource = func(context.Context, string) (ListReading, error) { return ListReading{Titles: in}, nil }
	w.svc.Titles = func(_ context.Context, keys []core.RatingKey) (out []core.Title, err error) {
		for _, k := range keys {
			film := core.Title{Key: k, Type: core.TypeMovie}
			if k != undated {
				film.Released = w.clock.db.AddDate(-1, 0, 0)
			}
			if k == future {
				film.Released = w.clock.db.AddDate(1, 0, 0)
			}
			out = append(out, film)
		}
		return out, nil
	}
	w.svc.HomeWaits = func(_ context.Context, films []core.Title) (map[core.RatingKey]HomeWait, error) {
		out := map[core.RatingKey]HomeWait{}
		for _, f := range films {
			if f.Key == cinema || f.Key == wanted {
				out[f.Key] = HomeWait{}
			}
		}
		return out, nil
	}
	var bound Keep
	for _, key := range []core.RatingKey{held, wanted} {
		if k := must(w.svc.Keep(ctx, keeper, key)); key == held {
			bound = k
		}
	}
	if _, err := w.db.ExecContext(ctx, `UPDATE keep_bindings SET ever_held=1 WHERE keep_id=?`, bound.ID); err != nil {
		t.Fatal(err)
	}
	must(w.svc.KeepShow(ctx, keeper, core.ShowKey(24), nil))

	// What a preview of each show says, for the same policy.
	sum := func(p Policy, shows ...int64) (out ListPreview) {
		for _, n := range shows {
			one := must(w.svc.Preview(ctx, keeper, core.ShowKey(n), &p, nil, 1, 100))
			out.Upcoming += one.Upcoming
			out.Unknown += one.Unknown
			out.Episodes += one.Included - one.Kept
			for _, s := range one.Seasons {
				if s.Included > s.Kept {
					out.Seasons++
				}
			}
		}
		return out
	}
	whole := Policy{All: true, Future: true}
	for _, c := range []struct {
		name   string
		choice ListChoice
		policy Policy
		shows  []int64
		want   ListPreview
	}{
		{"everything", ListChoice{}, whole, []int64{21, 22}, ListPreview{Titles: 9, Counts: 9, Films: 4, FilmsKept: 2, FilmsHeld: 1, FilmsWaiting: 1, Shows: 5, ShowsKept: 1, ShowsUnknown: 2}},
		{"the first three", ListChoice{First: 3}, whole, []int64{21}, ListPreview{Titles: 9, Counts: 3, Films: 2, FilmsKept: 2, FilmsHeld: 1, Shows: 1}},
		{"new episodes only", ListChoice{Shows: &Policy{Future: true}}, Policy{Future: true}, []int64{21, 22}, ListPreview{Titles: 9, Counts: 9, Films: 4, FilmsKept: 2, FilmsHeld: 1, FilmsWaiting: 1, Shows: 5, ShowsKept: 1, ShowsUnknown: 2}},
		{"one season and the specials", ListChoice{Shows: &Policy{Seasons: []int{2}, Specials: true}}, Policy{Seasons: []int{2}, Specials: true}, []int64{21, 22}, ListPreview{Titles: 9, Counts: 9, Films: 4, FilmsKept: 2, FilmsHeld: 1, FilmsWaiting: 1, Shows: 5, ShowsKept: 1, ShowsUnknown: 2}},
	} {
		c.choice.Source = "a:1"
		got := must(w.svc.PreviewList(ctx, keeper, c.choice))
		s := sum(c.policy, c.shows...)
		c.want.Seasons, c.want.Episodes, c.want.Upcoming, c.want.Unknown = s.Seasons, s.Episodes, s.Upcoming, s.Unknown
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
		if c.name == "everything" && (got.Seasons != 6 || got.Episodes != 18 || got.Upcoming != 2) {
			t.Errorf("counted %+v", got)
		}
	}

	// Not out yet, without a date, stopped by hand, and a show of which only what is
	// held is left.
	left := must(w.svc.KeepShow(ctx, keeper, core.ShowKey(22), nil))
	for _, q := range []string{
		fmt.Sprintf(`UPDATE keep_reasons SET reason='left',source='list:1' WHERE keep_id=%d AND reason<>'monitor'`, left.ID),
		fmt.Sprintf(`INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES(1,%d,0,'stopped'),(1,%d,0,'stopped')`, core.ShowKey(21), open),
	} {
		if _, err := w.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	in = []core.RatingKey{core.ShowKey(21), core.ShowKey(22), open, future, undated}
	got := must(w.svc.PreviewList(ctx, keeper, ListChoice{Source: "a:1"}))
	if got.Counts != 5 || got.Stopped != 2 || got.Films != 2 || got.FilmsWaiting != 2 || got.Shows != 1 || got.ShowsKept != 0 || got.Episodes == 0 {
		t.Errorf("stopped, and only left: %+v", got)
	}

	in = nil
	for n := range int64(maxPreviewShows + 5) {
		in = append(in, core.ShowKey(1000+n))
	}
	if got := must(w.svc.PreviewList(ctx, keeper, ListChoice{Source: "a:1"})); got.ShowsUncounted != 5 || got.ShowsUnknown != maxPreviewShows {
		t.Errorf("a long list: %+v", got)
	}
	if _, err := w.svc.PreviewList(ctx, actor(2, "sources.view"), ListChoice{Source: "a:1"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("for a reader: %v", err)
	}
}

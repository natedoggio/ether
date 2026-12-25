package catalog

import (
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Which episode of one provider's order is which of another's, by what both say of
// it. An episode is written "s1e2 2020-01-08 Title"; two lists that name one episode
// by the same letter in front mean the same one.
func TestPairEpisodes(t *testing.T) {
	type list = []string
	// weekly are n episodes a week apart, from a day on, called by letters from a.
	weekly := func(season int, from string, step, n int, letter byte, names string) (out list) {
		day, err := time.Parse(time.DateOnly, from)
		if err != nil {
			t.Fatal(err)
		}
		for i := range n {
			title := ""
			if names != "" {
				title = fmt.Sprintf("%s %c", names, letter+byte(i))
			}
			out = append(out, fmt.Sprintf("%c s%de%d %s %s", letter+byte(i), season, i+1, day.AddDate(0, 0, step*i).Format(time.DateOnly), title))
		}
		return out
	}
	join := func(lists ...list) (out list) {
		for _, l := range lists {
			out = append(out, l...)
		}
		return out
	}
	both := func(n int) (out string) { return "abcdefghijklmnopqrstuvwxyz"[:n] }
	for _, tc := range []struct {
		name     string
		was, now list
		want     string // the letters that are proven
		part     bool   // the first season of was is not whole
		unloaded bool   // now is not loaded to the end
	}{
		{name: "one date and one title", was: list{"a s1e1 2020-01-01 Pilot"}, now: list{"x s1e1 2020-01-08 Second", "a s1e2 2020-01-01 The Pilot!"}, want: "a", unloaded: true},
		{name: "a number alone", was: list{"a s1e1 2020-01-01 Pilot"}, now: list{"x s1e1 2020-03-01 Second"}},
		{name: "parts written in three ways", was: list{"a s1e1 2020-01-01 Exile, Part 1", "b s1e2 2020-01-01 Exile: Part II", "c s1e3 2020-01-01 Exile Pt. 3"}, now: list{"a s1e1 2020-01-01 Exile (1)", "b s1e2 2020-01-01 Exile (2)", "c s1e3 2020-01-01 Exile (3)"}, want: "abc", unloaded: true},
		{name: "a title that several have on one day", was: list{"a s1e1 2020-01-01 TBA", "b s1e2 2020-01-01 TBA"}, now: list{"a s1e1 2020-01-01 TBA"}},
		{name: "a title that several have on one day in the new list", was: list{"a s1e1 2020-01-01 TBA"}, now: list{"a s1e1 2020-01-01 TBA", "b s1e2 2020-01-01 TBA"}},
		{name: "no title on one day with none", was: list{"a s1e1 2020-01-01"}, now: list{"x s1e1 2020-01-01", "y s1e2 2020-01-01"}},

		{name: "a season in two languages", was: weekly(1, "2020-01-01", 7, 8, 'a', "Folge"), now: weekly(1, "2020-01-01", 7, 8, 'a', "Episode"), want: both(8)},
		{name: "a season in two languages, which one splits", was: weekly(1, "2020-01-01", 7, 8, 'a', "Folge"),
			now: join(weekly(1, "2020-01-01", 7, 4, 'a', "Episode"), weekly(2, "2020-01-29", 7, 4, 'e', "Episode")), want: both(8)},
		{name: "with a special and one more between", was: weekly(1, "2020-01-01", 7, 8, 'a', ""),
			now: join(weekly(1, "2020-01-01", 7, 8, 'a', "Episode"), list{"x s0e1 2020-01-05 Making of", "y s1e9 2020-01-06 Recap"}), want: both(8)},
		{name: "a special on the day of one", was: weekly(1, "2020-01-01", 7, 8, 'a', ""), now: join(weekly(1, "2020-01-01", 7, 8, 'a', ""), list{"x s0e1 2020-01-08 Making of"})},
		{name: "a special in the place of one", was: weekly(1, "2020-01-01", 7, 3, 'a', ""), now: join(weekly(1, "2020-01-01", 7, 2, 'a', ""), list{"x s0e1 2020-01-15 Making of"})},
		{name: "a day off", was: weekly(1, "2020-01-01", 7, 8, 'a', ""), now: weekly(1, "2020-01-02", 7, 8, 'a', "")},
		{name: "one without a date", was: join(weekly(1, "2020-01-01", 7, 3, 'a', ""), list{"d s1e4 - Last"}), now: weekly(1, "2020-01-01", 7, 4, 'a', "")},
		{name: "two on one day", was: join(weekly(1, "2020-01-01", 7, 3, 'a', ""), list{"d s1e4 2020-01-15"}), now: weekly(1, "2020-01-01", 7, 3, 'a', "")},
		{name: "two on one day in the new list", was: weekly(1, "2020-01-01", 7, 3, 'a', ""), now: join(weekly(1, "2020-01-01", 7, 3, 'a', ""), list{"d s1e4 2020-01-15"})},
		{name: "all on one day", was: weekly(1, "2020-01-01", 0, 8, 'a', "Folge"), now: weekly(1, "2020-01-01", 0, 8, 'a', "Episode")},
		{name: "the first two joined", was: weekly(1, "2020-01-01", 7, 4, 'a', ""), now: join(list{"a s1e1 2020-01-01"}, weekly(1, "2020-01-15", 7, 2, 'c', ""))},
		{name: "one season holds and one does not", was: join(weekly(1, "2020-01-01", 7, 3, 'a', ""), weekly(2, "2021-01-01", 7, 3, 'd', "")),
			now: join(weekly(1, "2020-01-01", 7, 3, 'a', ""), weekly(2, "2021-01-02", 7, 3, 'd', "")), want: "abc"},
		{name: "a season that is not whole", was: weekly(1, "2020-01-01", 7, 8, 'a', ""), now: weekly(1, "2020-01-01", 7, 8, 'a', ""), part: true},
		{name: "a list that is not loaded to the end", was: weekly(1, "2020-01-01", 7, 8, 'a', ""), now: weekly(1, "2020-01-01", 7, 8, 'a', ""), unloaded: true},

		// A show that never pauses, of which one list is a day or a week off: all dates
		// of a season in the middle are there, each for the neighbour.
		{name: "every day, a day off", was: join(weekly(1, "2020-01-01", 1, 5, 'a', ""), weekly(2, "2020-01-06", 1, 5, 'f', ""), weekly(3, "2020-01-11", 1, 5, 'k', "")),
			now: weekly(1, "2020-01-02", 1, 15, 'a', "")},
		{name: "every week, a week off", was: join(weekly(1, "2020-01-01", 7, 5, 'a', ""), weekly(2, "2020-02-05", 7, 5, 'f', ""), weekly(3, "2020-03-11", 7, 5, 'k', "")),
			now: weekly(1, "2019-12-25", 7, 15, 'a', "")},
		{name: "every week, a week off after two are joined", was: join(weekly(1, "2020-01-01", 7, 5, 'a', ""), weekly(2, "2020-02-05", 7, 5, 'f', ""), weekly(3, "2020-03-11", 7, 5, 'k', "")),
			now: join(weekly(1, "2020-01-01", 7, 6, 'a', ""), weekly(2, "2020-02-12", 7, 8, 'h', ""))},
		// Such a show has no proof by dates, right or not.
		{name: "every day, and right", was: join(weekly(1, "2020-01-01", 1, 5, 'a', ""), weekly(2, "2020-01-06", 1, 5, 'f', "")), now: weekly(1, "2020-01-01", 1, 10, 'a', "")},
		{name: "an episode zero, and a week off", was: weekly(1, "2020-01-01", 7, 4, 'a', "Episode"), now: join(list{"x s1e0 2020-01-01 Preview"}, weekly(1, "2020-01-08", 7, 4, 'a', "Episode"))},
		{name: "a new season with one episode", was: join(weekly(1, "2020-01-01", 7, 4, 'a', ""), list{"e s2e1 2021-01-01"}), now: join(weekly(1, "2020-01-01", 7, 4, 'a', ""), list{"e s2e1 2021-01-01"}), want: "abcde"},
	} {
		read := func(l list) (out []factEpisode, letters string) {
			for i, text := range l {
				var letter, date string
				var season, episode int
				if _, err := fmt.Sscanf(text, "%s s%de%d %s", &letter, &season, &episode, &date); err != nil {
					t.Fatalf("%s: %q: %v", tc.name, text, err)
				}
				title := ""
				if at := len(fmt.Sprintf("%s s%de%d %s", letter, season, episode, date)); at < len(text) {
					title = text[at+1:]
				}
				out = append(out, factEpisode{key: core.RatingKey(i + 1), season: season, title: episodeName(title), day: airDay(metadataDate(date))})
				letters += letter
			}
			return out, letters
		}
		was, a := read(tc.was)
		now, b := read(tc.now)
		whole := map[int]bool{1: !tc.part, 2: true, 3: true}
		got := map[byte]byte{}
		for i, j := range pairEpisodes(was, now, whole, !tc.unloaded) {
			got[a[i]] = b[j]
		}
		want := map[byte]byte{}
		for i := range len(tc.want) {
			want[tc.want[i]] = tc.want[i]
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: %q, want %q", tc.name, got, want)
		}
	}
}

package catalog

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Which episode of one provider's order is which of another's, by what both say of
// it. An episode is written "s1e2 2020-01-08 Title"; two lists that name one episode
// by the same letter in front mean the same one.
func TestPairEpisodes(t *testing.T) {
	type list = []string
	// weekly are n episodes some days apart, from a day on, called by letters, or for
	// "#" by their numbers.
	weekly := func(season int, from string, step, n int, letter byte, names string) (out list) {
		day, err := time.Parse(time.DateOnly, from)
		if err != nil {
			t.Fatal(err)
		}
		for i := range n {
			title := ""
			if number, ok := strings.CutPrefix(names, "#"); ok {
				title = fmt.Sprint(number, " ", i+1)
			} else if names != "" {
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
		{name: "parts written in three ways", was: list{"x s1e1 2019-12-01 Home", "y s1e2 2019-12-08 Harbour", "z s1e3 2019-12-15 Storm", "a s1e4 2020-01-01 Exile, Part 1", "b s1e5 2020-01-01 Exile: Part II", "c s1e6 2020-01-01 Exile Pt. 3"},
			now: list{"x s1e1 2019-12-01 Home", "y s1e2 2019-12-08 Harbour", "z s1e3 2019-12-15 Storm", "a s1e4 2020-01-01 Exile (1)", "b s1e5 2020-01-01 Exile (2)", "c s1e6 2020-01-01 Exile (3)"}, want: "xyzabc", unloaded: true},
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

		// The clocks of two providers differ, and so do their dates.
		{name: "titles, a day off", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15 Storm"}, now: list{"b s1e1 2020-01-09 Harbour", "a s1e2 2020-01-02 Home", "c s1e3 2020-01-14 Storm"}, want: "abc", unloaded: true},
		{name: "titles, two days off and three", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour"}, now: list{"a s1e1 2020-01-03 Home", "b s1e2 2020-01-11 Harbour"}, want: "a"},
		{name: "a title of every year", was: list{"a s1e9 2020-12-25 Christmas", "b s2e9 2021-12-25 Christmas"}, now: list{"a s1e9 2020-12-26 Christmas", "b s2e9 2021-12-25 Christmas"}, want: "ab"},
		{name: "a title of every week, a week off", was: list{"a s1e1 2020-01-01 Open Stage", "b s1e2 2020-01-08 Open Stage"}, now: list{"b s1e1 2020-01-01 Open Stage", "c s1e2 2020-01-08 Open Stage"}},
		{name: "a title that came back, and once without a date", was: list{"a s1e1 2020-01-01 Home"}, now: list{"a s1e1 2020-01-01 Home", "x s1e2 - Home"}},
		{name: "an episode in one and a special in the other", was: list{"a s0e1 2020-01-01 Pilot"}, now: list{"x s1e1 2020-01-01 Pilot"}},
		{name: "no title yet", was: list{"a s1e8 2020-02-19 TBA"}, now: list{"b s1e7 2020-02-18 TBA"}},
		{name: "the only one with its number, a day off", was: list{"a s1e5 2020-02-05 Episode 5"}, now: list{"x s1e5 2020-02-04 Episode 5"}},
		{name: "two changed places, and the dates fit in one way", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15 Storm", "d s1e4 2020-01-22 Return"},
			now: list{"a s1e1 2020-01-01 Home", "c s1e2 2020-01-08 Storm", "b s1e3 2020-01-15 Harbour", "d s1e4 2020-01-22 Return"}, want: "ad"},
		{name: "a season of two", was: weekly(1, "2020-01-01", 7, 2, 'a', ""), now: weekly(1, "2020-01-01", 7, 2, 'a', "")},

		// A title that only repeats the number says no more than the number.
		{name: "numbers for titles on one day, two joined", was: weekly(1, "2020-01-01", 0, 4, 'a', "#Episode"), now: list{"a s1e1 2020-01-01 Episode 1", "c s1e2 2020-01-01 Episode 2", "d s1e3 2020-01-01 Episode 3"}},
		{name: "numbers for titles on one day, one more in front", was: weekly(1, "2020-01-01", 0, 4, 'a', "#Folge"), now: join(list{"x s1e1 2020-01-01 Folge 1"}, weekly(1, "2020-01-01", 0, 4, 'b', "#Folge"))},
		{name: "two such titles among others", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm", "d s1e4 2020-01-01 Episode 4", "e s1e5 2020-01-01 Episode 5"},
			now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "x s1e3 2020-01-01 Recap", "c s1e6 2020-01-01 Storm", "e s1e4 2020-01-01 Episode 4", "f s1e5 2020-01-01 Episode 5"}, want: "abc"},
		{name: "numbers through all seasons", was: join(weekly(1, "2020-01-01", 7, 2, 'a', "#Episode"), list{"c s2e1 2021-01-01 Episode 3", "d s2e2 2021-01-01 Episode 4", "e s2e3 2021-01-01 Storm", "f s2e4 2021-01-01 Home", "g s2e5 2021-01-01 Harbour"}),
			now: join(weekly(1, "2020-01-01", 7, 2, 'a', "#Episode"), list{"x s2e1 2021-01-01 Episode 3", "c s2e2 2021-01-01 Episode 4"}), want: "ab"},
		{name: "number words nobody knows", was: list{"a s1e1 2020-01-01 Kapitel Eins", "b s1e2 2020-01-01 Kapitel Zwei", "c s1e3 2020-01-01 Kapitel Drei"}, now: list{"a s1e1 2020-01-01 Kapitel Eins", "c s1e2 2020-01-01 Kapitel Zwei"}},
		{name: "numbers without a space", was: list{"a s1e1 2020-01-01 第一話", "b s1e2 2020-01-01 第二話", "c s1e3 2020-01-01 第3話"}, now: list{"a s1e1 2020-01-01 第一話", "c s1e2 2020-01-01 第二話"}},
		{name: "numbers for titles, each on its day", was: weekly(1, "2020-01-01", 7, 4, 'a', "#Episode"), now: weekly(1, "2020-01-01", 7, 4, 'a', "#Episode"), want: "abcd"},
		{name: "numbers for titles, each on its day as far as is loaded", was: weekly(1, "2020-01-01", 7, 4, 'a', "#Episode"), now: weekly(1, "2020-01-01", 7, 4, 'a', "#Episode"), unloaded: true},

		// A season on one day, of which one title is written differently: the one left
		// over in one list is the one left over in the other.
		{name: "one left over", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 The Port", "c s1e3 2020-01-01 Storm"}, want: "abc"},
		{name: "one left over on each of two days", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-08 Storm", "d s1e4 2020-01-08 Return"},
			now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 The Port", "c s1e3 2020-01-08 Tempest", "d s1e4 2020-01-08 Return"}, want: "abcd"},
		{name: "two left over", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm", "d s1e4 2020-01-01 Return"},
			now: list{"a s1e1 2020-01-01 Home", "c s1e2 2020-01-01 Tempest", "b s1e3 2020-01-01 The Port", "d s1e4 2020-01-01 Return"}, want: "ad"},
		{name: "one left over, two changed places", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm", "d s1e4 2020-01-01 Return"},
			now: list{"b s1e1 2020-01-01 Harbour", "a s1e2 2020-01-01 Home", "c s1e3 2020-01-01 Storm", "x s1e4 2020-01-01 Bonus"}, want: "abc"},
		{name: "one left over, one more in the new list", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm"},
			now: list{"a s1e1 2020-01-01 Home", "x s1e2 2020-01-01 Preview", "c s1e3 2020-01-01 Storm", "b s1e4 2020-01-08 The Port"}, want: "ac"},
		{name: "one left over, on another day", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm"}, now: list{"a s1e1 2020-01-01 Home", "x s1e2 2020-01-02 The Port", "c s1e3 2020-01-01 Storm"}, want: "ac"},
		{name: "one left over, which is a special there", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm"},
			now: list{"a s1e1 2020-01-01 Home", "x s1e2 2020-01-01 Recap", "c s1e3 2020-01-01 Storm", "b s0e1 2020-03-01 Harbour"}, want: "ac"},
		{name: "too few that are known", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15 Storm", "d s1e4 - Return", "e s1e5 - End"},
			now: list{"a s1e1 2020-01-01 Home", "x s1e2 2020-01-08 Port", "y s1e3 2020-01-15 Tempest", "z s1e4 - Back", "w s1e5 - Fin"}, want: "a"},
		{name: "one known of two", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour"}, now: list{"a s1e1 2020-01-01 Home", "x s1e2 2020-01-01 The Port"}, want: "a"},
		{name: "one left over, the season not whole", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 The Port", "c s1e3 2020-01-01 Storm"}, want: "ac", part: true},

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
		{name: "a new season with one episode", was: join(weekly(1, "2020-01-01", 7, 4, 'a', ""), list{"e s2e1 2021-01-01"}), now: join(weekly(1, "2020-01-01", 7, 4, 'a', ""), list{"e s2e1 2021-01-01"}), want: "abcd"},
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
				out = append(out, factEpisode{key: core.RatingKey(i + 1), season: season, number: episode, title: episodeName(title), day: airDay(metadataDate(date))})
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

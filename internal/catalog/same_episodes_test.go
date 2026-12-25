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
	const day = "2020-01-01"
	numbers := func(from string, step, n int, letter byte) list { return weekly(1, from, step, n, letter, "#Episode") }
	for _, tc := range []struct {
		name     string
		was, now list
		want     string // the letters that are proven
		part     bool   // the first season of was is not whole
		partial  bool   // the second one of was is not
		lacking  bool   // the specials of was are not
		unloaded bool   // the first season of now is not whole
		missing  bool   // another one of now is not
		bonus    bool   // the specials of now are not
	}{
		// By title.
		{name: "one title, two days apart, a third and more", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15 Storm"}, now: list{"b s1e1 2020-01-10 Harbour!", "a s1e2 2020-01-02 The Home", "c s1e3 2020-01-18 Storm"}, want: "ab"},
		{name: "a list that is not whole", was: list{"a s1e1 2020-01-01 Home"}, now: list{"a s1e1 2020-01-01 Home"}, unloaded: true},
		{name: "the other list is not whole", was: list{"a s1e1 2020-01-01 Home"}, now: list{"a s1e1 2020-01-01 Home"}, part: true},
		{name: "another season of the old list is not whole", was: list{"a s1e1 2020-01-01 Home"}, now: list{"a s1e1 2020-01-02 Home"}, want: "a", partial: true},
		{name: "another season of the new list is not whole", was: list{"a s1e1 2020-01-01 Home"}, now: list{"a s1e1 2020-01-02 Home"}, missing: true},
		{name: "ordinals", was: list{"a s1e4 2020-01-01 4th Episode", "b s1e5 2020-01-02 Episode 5th"}, now: list{"b s1e4 2020-01-01 4th Episode", "c s1e5 2020-01-02 Episode 5th"}},
		{name: "a word for episode that nobody knows", was: list{"a s1e1 2020-01-01 1. r\u00e9sz", "b s1e2 2020-01-02 2. r\u00e9sz", "c s1e3 2020-01-03 Jakso 3", "d s1e4 2020-01-04 Jakso 4"}, now: list{"b s1e1 2020-01-02 1. r\u00e9sz", "c s1e2 2020-01-03 2. r\u00e9sz", "d s1e3 2020-01-04 Jakso 3", "e s1e4 2020-01-05 Jakso 4"}},
		{name: "numbers written together with a word", was: list{"a s1e1 2020-01-01 Episode1", "b s1e2 2020-01-02 Ep02", "c s1e3 2020-01-03 \u30a8\u30d4\u30bd\u30fc\u30c91", "d s1e4 2020-01-04 \u30a8\u30d4\u30bd\u30fc\u30c92", "e s1e5 2020-01-05 \uc5d0\ud53c\uc18c\ub4dc\u0663", "f s1e6 2020-01-06 Jakso6", "g s1e7 2020-01-07 Jakso7"}, now: list{"b s1e1 2020-01-02 Episode1", "c s1e2 2020-01-03 Ep02", "d s1e3 2020-01-04 \u30a8\u30d4\u30bd\u30fc\u30c91", "e s1e4 2020-01-05 \u30a8\u30d4\u30bd\u30fc\u30c92", "f s1e5 2020-01-06 \uc5d0\ud53c\uc18c\ub4dc\u0663", "g s1e6 2020-01-07 Jakso6", "h s1e7 2020-01-08 Jakso7"}},
		{name: "the only one with a label", was: list{"a s1e1 2020-01-01 \u30a8\u30d4\u30bd\u30fc\u30c91", "b s1e2 2020-01-02 Home"}, now: list{"b s1e1 2020-01-02 \u30a8\u30d4\u30bd\u30fc\u30c91", "x s1e2 2020-01-03 Harbour"}},
		{name: "specials that are not whole", was: list{"a s0e1 2020-01-01 Home"}, now: list{"a s0e1 2020-01-01 Home"}, lacking: true},
		{name: "a season in days, another one of the old list is not whole", was: weekly(1, day, 7, 4, 'a', ""), now: weekly(1, day, 7, 4, 'a', ""), want: "abcd", partial: true},
		{name: "a name and numbers", was: list{"a s1e1 2020-01-01 The One With Two Parts", "b s1e2 2020-01-08 4 Days Out"}, now: list{"b s1e1 2020-01-08 4 Days Out", "a s1e2 2020-01-01 The One With Two Parts"}, want: "ab"},
		{name: "no name", was: list{"a s1e1 2020-01-01 Pilot", "b s1e2 2020-01-08 Episode I", "c s1e3 2020-01-15 To Be Confirmed", "d s1e4 2020-01-22 Kapitel Eins", "e s1e5 2020-01-29 \u7b2c\u4e00\u8a71", "f s1e6 2020-02-05 Part 2", "g s1e7 2020-02-12 Season Finale"},
			now: list{"b s1e1 2020-01-01 Pilot", "a s1e2 2020-01-08 Episode I", "d s1e3 2020-01-15 To Be Confirmed", "c s1e4 2020-01-22 Kapitel Eins", "f s1e5 2020-01-29 \u7b2c\u4e00\u8a71", "e s1e6 2020-02-05 Part 2", "x s1e7 2020-02-19 Season Finale"}},
		{name: "two parts, joined in the other list", was: list{"a s1e1 2020-01-01 Weight Loss", "b s1e2 2020-01-01 Weight Loss (2)"}, now: list{"x s1e1 2020-01-01 Weight Loss"}},
		{name: "the other part has the number", was: list{"a s1e1 2020-01-01 Exile (1)", "b s1e2 2020-01-02 Exile"}, now: list{"a s1e1 2020-01-01 Exile", "b s1e2 2020-01-02 Exile, Part 2"}},
		{name: "a title of every year", was: list{"a s1e9 2020-12-25 Christmas", "b s2e9 2021-12-25 Christmas"}, now: list{"a s1e9 2020-12-26 Christmas", "b s2e9 2021-12-25 Christmas"}},
		{name: "a title of every week, a week off", was: list{"a s1e1 2020-01-01 Open Stage", "b s1e2 2020-01-08 Open Stage"}, now: list{"b s1e1 2020-01-01 Open Stage", "c s1e2 2020-01-08 Open Stage"}},
		{name: "a title that is there once more without a date", was: list{"a s1e1 2020-01-01 Home"}, now: list{"a s1e1 2020-01-01 Home", "x s1e2 - Home"}},
		{name: "an episode in one and a special in the other", was: list{"a s0e1 2020-01-01 Home"}, now: list{"x s1e1 2020-01-01 Home"}},
		{name: "specials, of the day and a day off", was: list{"a s0e1 2020-01-01 On Set", "b s0e2 2020-02-01 The Music"}, now: list{"a s0e2 2020-01-01 On Set", "b s0e1 2020-02-02 The Music"}, want: "a"},
		{name: "specials that are not all there", was: list{"a s0e1 2020-01-01 On Set"}, now: list{"a s0e2 2020-01-01 On Set"}, bonus: true},
		{name: "a special of a kind", was: list{"a s0e1 2020-01-01 Behind the Scenes"}, now: list{"a s0e1 2020-01-01 Making Of", "x s0e2 2020-01-01 Behind the Scenes"}},

		// By the season.
		{name: "two languages", was: weekly(1, day, 7, 8, 'a', "Folge"), now: weekly(1, day, 7, 8, 'a', "Episode"), want: both(8)},
		{name: "two languages, numbers", was: weekly(1, day, 7, 4, 'a', "#Folge"), now: numbers(day, 7, 4, 'a'), want: "abcd"},
		{name: "a day off", was: weekly(1, day, 7, 8, 'a', ""), now: weekly(1, "2020-01-02", 7, 8, 'a', ""), want: both(8)},
		{name: "a day off, the other way", was: weekly(1, day, 2, 8, 'a', ""), now: weekly(1, "2019-12-31", 2, 8, 'a', ""), want: both(8)},
		{name: "two days off", was: weekly(1, day, 7, 8, 'a', ""), now: weekly(1, "2020-01-03", 7, 8, 'a', "")},
		{name: "one of them a day off", was: weekly(1, day, 7, 3, 'a', ""), now: list{"a s1e1 2020-01-01", "b s1e2 2020-01-08", "c s1e3 2020-01-16"}},
		{name: "every day", was: weekly(1, day, 1, 8, 'a', ""), now: weekly(1, day, 1, 8, 'a', ""), want: both(8)},
		{name: "every day, a day off", was: weekly(1, day, 1, 10, 'x', ""), now: weekly(1, "2020-01-02", 1, 10, 'a', "")},
		{name: "two of them on two days, a day off", was: list{"a s1e1 2020-01-01", "b s1e2 2020-01-02", "c s1e3 2020-01-15"}, now: list{"x s1e1 2020-01-02", "y s1e2 2020-01-03", "z s1e3 2020-01-16"}},
		{name: "a season of two", was: weekly(1, day, 7, 2, 'a', ""), now: weekly(1, day, 7, 2, 'a', "")},
		{name: "one without a date", was: join(weekly(1, day, 7, 3, 'a', ""), list{"d s1e4 -"}), now: weekly(1, day, 7, 4, 'a', "")},
		{name: "a season that is not whole", was: weekly(1, day, 7, 8, 'a', ""), now: weekly(1, day, 7, 8, 'a', ""), part: true},
		{name: "a season that is not whole in the new list", was: weekly(1, day, 7, 8, 'a', ""), now: weekly(1, day, 7, 8, 'a', ""), unloaded: true},
		{name: "the specials", was: weekly(0, day, 7, 4, 'a', "#OVA"), now: weekly(0, day, 7, 4, 'a', "#OVA")},
		{name: "one season holds and one does not", was: join(weekly(1, day, 7, 3, 'a', ""), weekly(2, "2021-01-01", 7, 3, 'd', "")),
			now: join(weekly(1, day, 7, 3, 'a', ""), weekly(2, "2021-01-05", 7, 3, 'd', "")), want: "abc"},
		{name: "a special on the day of one", was: weekly(1, day, 7, 4, 'a', ""), now: join(weekly(1, day, 7, 4, 'a', ""), list{"x s0e1 2020-01-08 On Set"}), want: "acd"},
		{name: "a special on the day of one that has a name", was: weekly(1, day, 7, 4, 'a', "Port"), now: join(weekly(1, day, 7, 4, 'a', "Port"), list{"x s0e1 2020-01-08 On Set"}), want: "abcd"},
		{name: "all on one day, with names", was: weekly(1, day, 0, 4, 'a', "Port"), now: weekly(1, day, 0, 4, 'a', "Port"), want: "abcd"},
		{name: "all on one day, one of another name", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Storm"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 The Port", "c s1e3 2020-01-01 Storm"}, want: "ac"},
		{name: "all on one day, two languages", was: weekly(1, day, 0, 8, 'a', "Folge"), now: weekly(1, day, 0, 8, 'a', "Episode")},
		{name: "all on one day, numbers, and two changed places", was: numbers(day, 0, 6, 'a'), now: list{"b s1e1 2020-01-01 Episode 1", "a s1e2 2020-01-01 Episode 2", "c s1e3 2020-01-01 Episode 3", "d s1e4 2020-01-01 Episode 4", "e s1e5 2020-01-01 Episode 5", "f s1e6 2020-01-01 Episode 6"}},
		{name: "parts written in three ways", was: list{"a s1e1 2020-01-01 Exile, Part 1", "b s1e2 2020-01-01 Exile: Part II", "c s1e3 2020-01-01 Exile Pt. 3"}, now: list{"a s1e1 2020-01-01 Exile (1)", "b s1e2 2020-01-01 Exile (2)", "c s1e3 2020-01-01 Exile (3)"}},
		{name: "a word that nobody knows, on one day, and two changed places", was: list{"a s1e1 2020-01-01 1. r\u00e9sz", "b s1e2 2020-01-01 2. r\u00e9sz", "c s1e3 2020-01-08 3. r\u00e9sz"}, now: list{"b s1e1 2020-01-01 1. r\u00e9sz", "a s1e2 2020-01-01 2. r\u00e9sz", "c s1e3 2020-01-08 3. r\u00e9sz"}, want: "c"},
		{name: "one title twice on one day", was: list{"a s1e1 2020-01-01 Open Stage", "b s1e2 2020-01-01 Open Stage", "c s1e3 2020-01-08 Home"}, now: list{"b s1e1 2020-01-01 Open Stage", "a s1e2 2020-01-01 Open Stage", "c s1e3 2020-01-08 Home"}, want: "c"},
		{name: "a number twice", was: weekly(1, day, 7, 4, 'a', ""), now: join(weekly(1, day, 7, 4, 'a', ""), list{"x s1e2 2020-02-20"})},
		{name: "another season of the new list is not loaded, which can have one of these", was: weekly(1, day, 7, 4, 'a', "Port"), now: join(weekly(1, day, 7, 3, 'a', "Port"), list{"x s1e4 2020-01-22 Recap"}), missing: true},
		{name: "a title of every week", was: weekly(1, day, 7, 4, 'a', "#Folge"), now: list{"a s1e1 2020-01-01 Open Stage", "b s1e2 2020-01-08 Open Stage", "c s1e3 2020-01-15 Open Stage", "d s1e4 2020-01-22 Open Stage"}, want: "abcd"},

		// What speaks against it.
		{name: "two changed places", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15 Storm", "d s1e4 2020-01-22 Return"},
			now: list{"a s1e1 2020-01-01 Home", "c s1e2 2020-01-08 Storm", "b s1e3 2020-01-15 Harbour", "d s1e4 2020-01-22 Return"}, want: "ad"},
		{name: "two changed places, in two languages, one title in both", was: list{"a s1e1 2020-01-01 Un Soir", "b s1e2 2020-01-02 Berlin", "c s1e3 2020-01-03 La Fin", "d s2e1 2021-01-02 Berlin"},
			now: list{"a s1e1 2020-01-01 One Evening", "c s1e2 2020-01-02 The End", "b s1e3 2020-01-03 Berlin", "d s2e1 2021-01-02 Berlin"}},
		{name: "a title that is another one's in a later season", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15 Storm"},
			now: join(list{"x s1e1 2020-01-01", "y s1e2 2020-01-08", "z s1e3 2020-01-15"}, list{"c s2e1 2021-01-01 Storm"})},
		{name: "a special changed places with one of its day", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "c s1e3 2020-01-01 Stormy Night", "d s0e1 2020-01-01 Aftershow"},
			now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-01 Harbour", "d s1e3 2020-01-01 Bonus Aftershow", "c s0e1 2020-01-01 Storm"}, want: "ab"},

		// Numbers that do not mean the same.
		{name: "one season is two", was: weekly(1, day, 7, 8, 'a', "Folge"), now: join(weekly(1, day, 7, 4, 'a', "Episode"), weekly(2, "2020-01-29", 7, 4, 'e', "Episode"))},
		{name: "one season is two, with names", was: weekly(1, day, 7, 8, 'a', "Port"), now: join(weekly(1, day, 7, 4, 'a', "Port"), weekly(2, "2020-01-29", 7, 4, 'e', "Port")), want: both(8)},
		{name: "a preview in front, and a week off", was: numbers(day, 7, 10, 'b'), now: list{"x s1e1 2020-01-01 Episode 1", "b s1e2 2020-01-08 Episode 2", "c s1e3 2020-01-15 Episode 3", "d s1e4 2020-01-22 Episode 4", "e s1e5 2020-01-29 Episode 5", "f s1e6 2020-02-05 Episode 6", "g s1e7 2020-02-12 Episode 7", "h s1e8 2020-02-19 Episode 8", "i s1e9 2020-02-26 Episode 9", "j s1e10 2020-03-04 Episode 10", "k s1e11 2020-03-11 Episode 11"}},
		{name: "an episode zero, and a week off", was: weekly(1, day, 7, 4, 'a', "Episode"), now: join(list{"x s1e0 2020-01-01 Preview"}, weekly(1, "2020-01-08", 7, 4, 'a', "Episode"))},
		{name: "the first two joined", was: weekly(1, day, 7, 4, 'a', ""), now: list{"a s1e1 2020-01-01", "c s1e2 2020-01-15", "d s1e3 2020-01-22"}},
		{name: "every week, a week off", was: join(weekly(1, day, 7, 5, 'a', ""), weekly(2, "2020-02-05", 7, 5, 'f', "")), now: weekly(1, "2019-12-25", 7, 10, 'a', "")},
		{name: "numbers through all seasons", was: join(numbers(day, 7, 3, 'a'), list{"d s2e1 2021-01-01 Episode 4", "e s2e2 2021-01-01 Episode 5", "f s2e3 2021-01-01 Storm"}),
			now: join(numbers(day, 7, 3, 'a'), list{"x s2e1 2021-01-01 Episode 4", "d s2e2 2021-01-01 Episode 5", "f s2e3 2021-01-01 Storm"}), want: "abcf"},

		// A season that goes on.
		{name: "more at the end, two names", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15 Folge 3"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15 Episode 3", "x s1e4 -"}, want: "abc"},
		{name: "more at the end of the old list", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15", "d s1e4 2020-01-22"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15"}, want: "abc"},
		{name: "more at the end, one name", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08", "c s1e3 2020-01-15"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08", "c s1e3 2020-01-15", "x s1e4 2020-01-22"}, want: "a"},
		{name: "one more at the end of each", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15", "x s1e5 2020-01-29"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15", "y s1e4 2020-01-22"}, want: "ab"},
		{name: "one more at the end, which is another one's", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15", "d s2e1 2021-01-01 Storm"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15", "x s1e4 2020-05-01 Storm", "y s2e1 2021-01-01 Return"}, want: "ab"},
		{name: "one more between", was: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "d s1e4 2020-01-22"}, now: list{"a s1e1 2020-01-01 Home", "b s1e2 2020-01-08 Harbour", "c s1e3 2020-01-15", "d s1e4 2020-01-22"}, want: "ab"},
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
		got := map[byte]byte{}
		for i, j := range pairEpisodes(factList{was, map[int]bool{0: !tc.lacking, 1: !tc.part, 2: !tc.partial}, !tc.part && !tc.partial}, factList{now, map[int]bool{0: !tc.bonus, 1: !tc.unloaded, 2: true}, !tc.unloaded && !tc.missing}) {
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

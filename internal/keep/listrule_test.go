package keep

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// When a title that a reading does not have is gone from its list: at once where only a
// person takes titles off, and else after listGoneReadings new readings over listGoneAfter.
func TestGoneFromAList(t *testing.T) {
	const key, other = core.RatingKey(1), core.RatingKey(2)
	now := testEpoch
	long := missing{ms(now.Add(-listGoneAfter)), listGoneReadings - 1}
	for _, tc := range []struct {
		name string
		in   ListReading
		was  missing
		news listNews
		want bool
	}{
		{"of a list from outside", ListReading{}, missing{}, listAnew, false},
		{"for long, of a list from outside", ListReading{}, long, listAnew, true},
		{"for long, but not read anew", ListReading{}, long, listSame, false},
		{"taken off by a person", ListReading{Exact: true, Titles: []core.RatingKey{other}}, missing{}, listAnew, true},
		{"the last one", ListReading{Exact: true}, missing{}, listAnew, true},
		{"not read anew", ListReading{Exact: true}, missing{}, listSame, false},
		{"beyond the first titles that count", ListReading{Exact: true, Titles: []core.RatingKey{other, key}}, missing{}, listAnew, false},
		{"hidden by a rule", ListReading{Exact: true, Hidden: []core.RatingKey{key}}, missing{}, listAnew, false},
		{"hidden for long", ListReading{Exact: true, Hidden: []core.RatingKey{key}}, long, listAnew, true},
		{"of other sources than before", ListReading{Exact: true}, missing{}, listOthers, false},
		{"after it went with a source", ListReading{Exact: true}, missing{ms(now.Add(-time.Minute)), 1}, listAnew, false},
	} {
		if got := tc.in.gone(key, tc.was, tc.was.after(tc.news, now), tc.news, now); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

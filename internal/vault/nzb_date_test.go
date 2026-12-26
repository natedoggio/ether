package vault

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/nzb"
)

// Whatever an NZB has for the date of a file, its record can be stored and read again.
func TestDatesOfNZBsCanBeStored(t *testing.T) {
	for date, want := range map[string]int64{
		"1798271141":          1798271141,
		"1798271141618":       1798271141, // in milliseconds
		"253402300799":        253402300799,
		"253402300800":        253402300,
		"253402300799999":     253402300799,
		"253402300800000":     0,
		"9223372036854775807": 0,
		"-5":                  0,
		"soon":                0,
		"":                    0,
	} {
		doc, err := nzb.ParseMedia(fmt.Appendf(nil, `<nzb><file subject="a.mkv" poster="A" date="%s"><groups><group>test</group></groups><segments><segment bytes="9" number="1">a@a</segment></segments></file></nzb>`, date))
		if err != nil {
			t.Fatal(err)
		}
		data, err := Encode(&Record{Name: "a", Kind: KindUsenet, NZB: doc})
		if err != nil {
			t.Errorf("%q: %v", date, err)
			continue
		}
		got, err := Decode(data)
		if err != nil {
			t.Fatal(err)
		}
		at := got.NZB.Files[0].Date
		if want == 0 && !at.IsZero() || want != 0 && !at.Truncate(time.Second).Equal(time.Unix(want, 0)) {
			t.Errorf("%q: %v", date, at)
		}
	}
}

// The health of a release goes by the same dates as the rest.
func TestReleaseHealthGoesByTheDates(t *testing.T) {
	for date, want := range map[string]int64{"1700000000": 1700000000, "1700000000000": 1700000000, "253402300800000": 0} {
		_, newest, ok := nzb.ReleaseHealthIDs(fmt.Appendf(nil, `<nzb><file subject="a.mkv" date="%s"><segments><segment bytes="9" number="1">a@a</segment></segments></file></nzb>`, date))
		if !ok || want == 0 && !newest.IsZero() || want != 0 && !newest.Equal(time.Unix(want, 0)) {
			t.Errorf("%s: %v, %t", date, newest, ok)
		}
	}
}

package availability

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

func fedKeys(name string) []string { return releaseparse.TitleFeedKeys(core.IDs{}, []string{name}) }

// found are the rows of a name or an ID, read to the end by pages of n.
func (x *fixture) found(t *testing.T, n int, keys ...string) map[string]core.Release {
	t.Helper()
	out := map[string]core.Release{}
	for after := (*core.FeedPlace)(nil); ; {
		rows, next, err := x.s.FedRows(t.Context(), keys, after, n)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if _, twice := out[r.ID]; twice {
				t.Errorf("%s twice", r.ID)
			}
			out[r.ID] = r.Release
		}
		if after = next; after == nil {
			return out
		}
	}
}

func (x *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := x.s.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func (x *fixture) count(t *testing.T, query string, args ...any) (n int) {
	t.Helper()
	if err := x.s.db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (x *fixture) brings(t *testing.T, fed bool, rs ...core.Release) {
	t.Helper()
	write := x.s.retainFeed
	if fed {
		write = x.s.retainPage
	}
	if err := write(t.Context(), x.f.sources[0], rs); err != nil {
		t.Fatal(err)
	}
}

func lantern(id, name string) core.Release {
	return core.Release{ID: id, Name: name, Protocol: core.ProtocolTorrent, InfoHash: strings.Repeat("0", 40-len(id)) + strings.Map(func(r rune) rune { return 'a' + r%6 }, id), Size: 1000}
}

// The feeds that the cycle reads, those that a list needs one of, and those whose rows
// count are the same ones.
func TestWatchedFeeds(t *testing.T) {
	for name, tc := range map[string]struct {
		monitor bool
		chosen  []string
		polled  []string
	}{
		"all":                {true, nil, []string{"a", "b"}},
		"one is chosen":      {true, []string{"b"}, []string{"b"}},
		"one without a feed": {true, []string{"none"}, nil},
		"not watched":        {false, nil, []string{"a", "b"}},
	} {
		x := setup(t)
		x.f.sources = []core.ReleaseFeed{{ID: "a", Supported: true}, {ID: "b", Supported: true}, {ID: "none"}}
		x.c.Availability.Monitor, x.c.Availability.IndexerIDs = tc.monitor, tc.chosen
		var polled []string
		for _, f := range x.s.PolledFeeds() {
			polled = append(polled, f.ID)
		}
		watched := slices.Sorted(maps.Keys(x.s.watchedFeeds()))
		if want := map[bool][]string{true: tc.polled}[tc.monitor]; !slices.Equal(polled, tc.polled) || !slices.Equal(watched, want) || x.s.WatchesFeeds() != (len(want) > 0) {
			t.Errorf("%s: polled %v, watched %v, any %t", name, polled, watched, x.s.WatchesFeeds())
		}
	}
}

// What a feed brought stays as it was brought, whatever a cached search says of
// it, until the feed says otherwise.
func TestFedRowStaysAsBrought(t *testing.T) {
	x := setup(t)
	const name = "Paper.Lanterns.S01E01.1080p.WEB-DL.H264-GRP"
	row, cached := lantern("r", name), lantern("r", "Harbor.Lights.S01E01.1080p.WEB-DL.H264-GRP")
	cached.Size = 7
	x.brings(t, false, row)
	if got := x.found(t, 10, fedKeys("Paper Lanterns")...); len(got) != 0 {
		t.Fatalf("no feed brought %+v", got)
	}
	x.brings(t, true, row)
	x.brings(t, false, cached)
	got := x.found(t, 10, fedKeys("Paper Lanterns")...)
	if r := got["r"]; len(got) != 1 || r.Name != name || r.Size != 1000 || r.IndexerID != "f" {
		t.Errorf("after a cached search: %+v", got)
	}
	if got := x.found(t, 10, fedKeys("Harbor Lights")...); len(got) != 0 {
		t.Errorf("found by what a cached search said: %+v", got)
	}
	x.brings(t, true, cached) // now the feed says so
	if got := x.found(t, 10, fedKeys("Harbor Lights")...); got["r"].Size != 7 {
		t.Errorf("after the feed changed it: %+v", got)
	}
	if got := x.found(t, 10, fedKeys("Paper Lanterns")...); len(got) != 0 {
		t.Errorf("still found by its old name: %+v", got)
	}

	// The source is another one now: its old rows are no use to anyone.
	x.f.sources[0].Generation = "two"
	if got := x.found(t, 10, fedKeys("Harbor Lights")...); len(got) != 0 {
		t.Errorf("of the source as it was: %+v", got)
	}
	x.brings(t, false, row)
	if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_items WHERE feed_searched=1 AND feed_keys=0`); n != 1 {
		t.Errorf("%d rows are of a cached search", n)
	}
	if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_keys`); n != 0 {
		t.Errorf("%d keys of a row that no feed brought", n)
	}
	x.brings(t, true, row)
	if got := x.found(t, 10, fedKeys("Paper Lanterns")...); len(got) != 1 {
		t.Errorf("once the feed brings it: %+v", got)
	}
}

// Every row of a title is found, by whichever key, and only by the title's own.
func TestFedRowsAreFound(t *testing.T) {
	x := setup(t)
	var page []core.Release
	for n := range 300 {
		page = append(page, lantern(fmt.Sprint("r", n), fmt.Sprintf("Harbor.Lights.S01E%02d.1080p.WEB-DL-GRP", n%20+1)))
	}
	// The one release of its episode, listed first and long ago.
	last := lantern("the-101st", "Harbor.Lights.S01E21.1080p.WEB-DL-GRP")
	x.now = x.now.Add(-48 * time.Hour)
	x.brings(t, true, last)
	x.now = x.now.Add(48 * time.Hour)
	x.brings(t, true, page...)
	for _, n := range []int{7, 100, 256, 301, 1000} {
		if got := x.found(t, n, fedKeys("Harbor Lights")...); len(got) != 301 || got["the-101st"].Name != last.Name {
			t.Errorf("%d rows by pages of %d, among them %q", len(got), n, got["the-101st"].Name)
		}
	}

	id := lantern("id", "abcdef.S01E01.1080p.WEB-DL-GRP")
	id.TitleIDs = core.IDs{TVDB: 77, IMDB: "tt0000042"}
	bare := core.Release{ID: "bare", Name: "", TitleIDs: core.IDs{TMDB: 5}, InfoHash: strings.Repeat("e", 40)}
	echo := lantern("echo", "ghijkl.S01E01.1080p.WEB-DL-GRP")
	echo.TitleIDs, echo.TitleIDsEchoed = core.IDs{TVDB: 77}, true
	x.brings(t, true, id, bare, echo, lantern("year", "Depot.1984.S01E01.1080p.WEB-DL-GRP"), lantern("region", "Night.Fall.US.S01E01.1080p.WEB-DL-GRP"),
		lantern("number", "[Group] Tide Pool 2 - 01 [1080p]"), core.Release{ID: "nothing"})
	for name, c := range map[string]struct {
		keys []string
		want string
	}{
		"an ID":                     {[]string{"tvdb:77"}, "id"},
		"another of its IDs":        {releaseparse.TitleFeedKeys(core.IDs{IMDB: "tt42"}, nil), "id"},
		"its name beside an ID":     {fedKeys("abcdef"), "id"},
		"an ID and no name":         {[]string{"tmdb:5"}, "bare"},
		"a name with a year":        {fedKeys("Depot 1984"), "year"},
		"the name before the year":  {fedKeys("Depot"), "year"},
		"a name without a country":  {fedKeys("Night Fall"), "region"},
		"a name in one word":        {fedKeys("Nightfall"), "region"},
		"a name before a season":    {fedKeys("Tide Pool"), "number"},
		"that name with its number": {fedKeys("Tide Pool 2"), "number"},
		"another name":              {fedKeys("Night"), ""},
		"a number that is no ID":    {fedKeys("77"), ""},
		"nothing that could be one": {nil, ""},
	} {
		got := slices.Collect(maps.Keys(x.found(t, 10, c.keys...)))
		if strings.Join(got, " ") != c.want {
			t.Errorf("by %s: %v, want %q", name, got, c.want)
		}
	}

	// Not from a source that is not in use, nor without feeds.
	x.c.Availability.IndexerIDs = []string{"other"}
	if got := x.found(t, 10, "tvdb:77"); len(got) != 0 {
		t.Errorf("of a source that is switched off: %+v", got)
	}
	x.c.Availability.IndexerIDs = nil
	x.f.sources = nil
	if got := x.found(t, 10, "tvdb:77"); len(got) != 0 {
		t.Errorf("of a source that is gone: %+v", got)
	}
}

// A torrent that any feed ever called private is private, whoever lists it, also
// after the row is gone and Ether was started again.
func TestPrivateIsForGood(t *testing.T) {
	x := setup(t)
	t.Cleanup(core.ForgetPrivateHashes)
	twin := lantern("public", "Paper.Lanterns.S01E01.1080p.WEB-DL-GRP")
	secret := twin
	secret.ID, secret.Private, secret.Category = "private", true, 7000
	secret.InfoHash = strings.ToUpper(twin.InfoHash)
	dropped := strings.Repeat("d", 40)
	x.f.sources[0].Categories = []int{5000} // the private one is not even stored
	bare := core.Release{ID: "bare", Name: "Harbor.Lights.S01E01.1080p.WEB-DL-GRP", Private: true, Category: 5000}
	x.f.pages = [][]core.Release{{secret, bare}}
	x.s.d.Feeds = notingFeeds{x.f, dropped}
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_items`); n != 1 {
		t.Fatalf("%d rows", n)
	}
	x.exec(t, `DELETE FROM availability_feed_items`)
	core.ForgetPrivateHashes() // as a start does
	other := lantern("other", "Paper.Lanterns.S01E02.1080p.WEB-DL-GRP")
	hidden := lantern("hidden", "Paper.Lanterns.S01E03.1080p.WEB-DL-GRP")
	hidden.InfoHash = dropped
	none := lantern("none", "Paper.Lanterns.S01E04.1080p.WEB-DL-GRP")
	none.InfoHash = ""
	x.brings(t, true, twin, other, hidden, none)
	got := x.found(t, 10, fedKeys("Paper Lanterns")...)
	if len(got) != 4 || !got["public"].Private || !got["hidden"].Private || got["other"].Private || got["none"].Private {
		t.Errorf("%+v", got)
	}
	x.brings(t, false, twin)
	x.f.sources[0].Generation = "two"
	x.brings(t, false, twin)
	x.brings(t, true, twin)
	if got := x.found(t, 10, fedKeys("Paper Lanterns")...); !got["public"].Private {
		t.Error("public after the source changed")
	}
	if n := x.count(t, `SELECT COUNT(*) FROM availability_private_hashes`); n != 2 {
		t.Errorf("%d hashes", n)
	}
	if n := x.count(t, `SELECT COUNT(*) FROM availability_private_hashes WHERE hash=?`, twin.InfoHash); n != 1 {
		t.Error("the hash is not stored in lower case")
	}
}

// What a feed called private is private to a server that has seen no such row: from
// its start, from its next reading or as soon as it is asked for. What does not fit
// among those a process knows is found by asking alone.
func TestStoredPrivate(t *testing.T) {
	t.Cleanup(core.ForgetPrivateHashes)
	x := setup(t)
	core.ForgetPrivateHashes()
	var hashes []string
	for i := range 2*privatePage + 3 {
		hashes = append(hashes, fmt.Sprintf("%040x", i+1))
	}
	if err := x.s.notePrivate(t.Context(), hashes); err != nil {
		t.Fatal(err)
	}
	last := hashes[len(hashes)-1]
	if core.PrivateHashSeen(last) {
		t.Fatal("known already")
	}
	if err := x.s.NoteStoredPrivate(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, hash := range hashes {
		if !core.PrivateHashSeen(hash) {
			t.Fatalf("%s is not known", hash)
		}
	}
	core.ForgetPrivateHashes()
	for hash, want := range map[string]bool{strings.ToUpper(last): true, fmt.Sprintf("%040x", 1<<40): false, "": false, "none": false} {
		if got, err := x.s.StoredPrivate(t.Context(), hash); err != nil || got != want || core.PrivateHashSeen(hash) != want {
			t.Errorf("%q: %v, %v, known afterwards %v", hash, got, err, core.PrivateHashSeen(hash))
		}
	}
	x.exec(t, `DROP TABLE availability_private_hashes`)
	if _, err := x.s.StoredPrivate(t.Context(), last); err == nil || x.s.NoteStoredPrivate(t.Context()) == nil {
		t.Error("what cannot be read is public")
	}
	x = setup(t)
	x.exec(t, `UPDATE schema_migrations SET component='pending' WHERE component=?`, FedRows)
	x.exec(t, `DROP TABLE availability_private_hashes`)
	if got, err := x.s.StoredPrivate(t.Context(), last); got || err != nil || x.s.NoteStoredPrivate(t.Context()) != nil {
		t.Errorf("before the table is built: %v, %v", got, err)
	}
}

// notingFeeds are feeds whose client saw a private row that it did not return.
type notingFeeds struct {
	*fakeFeeds
	hash string
}

func (f notingFeeds) Recent(ctx context.Context, id string, offset, limit int) ([]core.Release, error) {
	core.NotePrivateHashes(ctx, []string{f.hash})
	return f.fakeFeeds.Recent(ctx, id, offset, limit)
}

// Whichever way a row goes, its keys go with it, and a private hash stays.
func TestKeysGoWithTheRow(t *testing.T) {
	old := func(x *fixture) { x.now = x.now.Add(-400 * 24 * time.Hour) }
	for name, c := range map[string]struct {
		before, gone func(*testing.T, *fixture)
		left         int // rows that a feed brought
	}{
		"by age": {
			before: func(_ *testing.T, x *fixture) { old(x) },
			gone:   func(_ *testing.T, x *fixture) { x.now = x.now.Add(400 * 24 * time.Hour) },
		},
		"by the limit": {
			gone: func(t *testing.T, x *fixture) {
				x.now, x.s.rowLimit = x.now.Add(time.Hour), 3
				x.brings(t, true, lantern("n1", "Harbor.Lights.S01E01-GRP"), lantern("n2", "Harbor.Lights.S01E02-GRP"), lantern("n3", "Harbor.Lights.S01E03-GRP"))
			},
			left: 3,
		},
		"with its source, by age": {
			before: func(_ *testing.T, x *fixture) { old(x) },
			gone: func(_ *testing.T, x *fixture) {
				x.f.sources = nil
				x.now = x.now.Add(400 * 24 * time.Hour)
			},
		},
		"overwritten after the source changed": {
			gone: func(t *testing.T, x *fixture) {
				x.f.sources[0].Generation = "two"
				x.brings(t, false, lantern("a", "Paper.Lanterns.S01E01-GRP"), lantern("b", "Paper.Lanterns.S01E02-GRP"))
			},
		},
		"by an older server, or any other way": {
			gone: func(t *testing.T, x *fixture) { x.exec(t, `DELETE FROM availability_feed_items`) },
		},
	} {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			x := setup(t)
			if c.before != nil {
				c.before(t, x)
			}
			a, b := lantern("a", "Paper.Lanterns.S01E01-GRP"), lantern("b", "Paper.Lanterns.S01E02-GRP")
			a.TitleIDs, a.Private = core.IDs{TVDB: 7}, true
			if err := x.s.notePrivate(t.Context(), privateOf([]core.Release{a, b})); err != nil {
				t.Fatal(err)
			}
			x.brings(t, true, a, b)
			if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_keys`); n != 3 {
				t.Fatalf("%d keys", n)
			}
			c.gone(t, x)
			if err := x.s.prune(t.Context()); err != nil {
				t.Fatal(err)
			}
			if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_items WHERE feed_searched=0`); n != c.left {
				t.Errorf("%d rows are left, want %d", n, c.left)
			}
			if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_keys WHERE id IN ('a','b')`); n != 0 {
				t.Errorf("%d keys are left", n)
			}
			if n := x.count(t, `SELECT COUNT(*) FROM availability_private_hashes`); n != 1 {
				t.Errorf("%d private hashes, want 1", n)
			}
		})
	}
}

// The limits are apart, and that of what searches found is the smaller one: they push out no
// row that a feed brought.
func TestRowLimitsAreApart(t *testing.T) {
	x := setup(t)
	if x.s.rowLimit != retainedRows || x.s.searchedLimit != searchedRows || searchedRows >= retainedRows {
		t.Fatal(x.s.rowLimit, x.s.searchedLimit)
	}
	x.s.rowLimit, x.s.searchedLimit = 5, 2
	x.brings(t, true, lantern("a", "Paper.Lanterns.S01E01-GRP"), lantern("b", "Paper.Lanterns.S01E02-GRP"), lantern("f", "Paper.Lanterns.S01E06-GRP"),
		lantern("g", "Paper.Lanterns.S01E07-GRP"), lantern("h", "Paper.Lanterns.S01E08-GRP"), lantern("i", "Paper.Lanterns.S01E09-GRP"))
	x.now = x.now.Add(time.Hour)
	x.brings(t, false, lantern("c", "Paper.Lanterns.S01E03-GRP"), lantern("d", "Paper.Lanterns.S01E04-GRP"), lantern("e", "Paper.Lanterns.S01E05-GRP"))
	if err := x.s.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := x.found(t, 10, fedKeys("Paper Lanterns")...); len(got) != 5 {
		t.Errorf("a feed's: %+v", got)
	}
	if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_items WHERE feed_searched=1`); n != 2 {
		t.Errorf("%d of a search", n)
	}
}

// asBefore makes all rows what an update finds: the columns have their defaults,
// and there are no keys and no private hashes.
func (x *fixture) asBefore(t *testing.T) {
	t.Helper()
	x.exec(t, `UPDATE availability_feed_items SET feed_searched=0,feed_keys=0,feed_first_at=0`)
	x.exec(t, `DELETE FROM availability_feed_keys`)
	x.exec(t, `DELETE FROM availability_private_hashes`)
}

func (x *fixture) unknown(t *testing.T, when string) {
	t.Helper()
	if rows, _, err := x.s.FedRows(t.Context(), fedKeys("Harbor Lights"), nil, 10); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Errorf("%s: %d rows, %v", when, len(rows), err)
	}
}

// Rows from before the update get their keys before any feed is polled, and
// until then it is not known what there is. One that cannot be read holds up no
// other.
func TestOldRowsGetKeys(t *testing.T) {
	x := setup(t)
	t.Cleanup(core.ForgetPrivateHashes)
	var page []core.Release
	for n := range 2*keyedEach + 10 {
		page = append(page, lantern(fmt.Sprint("r", n), fmt.Sprintf("Harbor.Lights.S01E%02d.1080p.WEB-DL-GRP", n%20+1)))
	}
	// The older of two of one torrent is private, and nobody else says so.
	page[3].Private, page[4].InfoHash = true, page[3].InfoHash
	x.brings(t, true, page...)
	x.exec(t, `UPDATE availability_feed_items SET seen_at=seen_at-90000 WHERE id='r3'`)
	x.exec(t, `UPDATE availability_feed_items SET payload='?' WHERE id='r5'`)
	x.asBefore(t)
	core.ForgetPrivateHashes()
	x.unknown(t, "after the update")

	// Neither a search nor the limits take the place of a row that was not read.
	x.f.sources[0].Generation, x.s.rowLimit = "two", 1
	x.brings(t, false, page...)
	if err := x.s.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	x.f.sources[0].Generation, x.s.rowLimit = "one", retainedRows
	if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_items WHERE generation='one' AND feed_searched=0`); n != len(page) {
		t.Fatalf("%d of %d rows are left", n, len(page))
	}

	polled := false
	x.s.d.Feeds = pollFeeds{x.f, func() {
		polled = true
		got := x.found(t, 100, fedKeys("Harbor Lights")...)
		if len(got) != len(page)-1 || !got["r3"].Private || !got["r4"].Private || got["r6"].Private {
			t.Errorf("when the feed is polled: %d rows, private %t %t", len(got), got["r3"].Private, got["r4"].Private)
		}
	}}
	if err := x.s.Cycle(t.Context()); err != nil || !polled {
		t.Fatalf("polled %t, %v", polled, err)
	}
	x.brings(t, true, lantern("new", "Harbor.Lights.S01E30.1080p.WEB-DL-GRP"))
	if got := x.found(t, 100, fedKeys("Harbor Lights")...); len(got) != len(page) {
		t.Errorf("%d rows afterwards", len(got))
	}
	// Rules that changed make all of them anew.
	x.exec(t, `UPDATE availability_feed_items SET feed_keys=feed_keys-1 WHERE id='r7'`)
	x.unknown(t, "a row by older rules")
}

// pollFeeds are feeds that say when they are polled.
type pollFeeds struct {
	*fakeFeeds
	poll func()
}

func (f pollFeeds) Recent(ctx context.Context, id string, offset, limit int) ([]core.Release, error) {
	f.poll()
	return f.fakeFeeds.Recent(ctx, id, offset, limit)
}

// While an upgrade has not built the tables no feed is polled and nothing is
// pruned, and what feeds brought is not known, which is not the same as nothing.
func TestFedRowsBeforeTheTables(t *testing.T) {
	x := setup(t)
	x.exec(t, `UPDATE schema_migrations SET component='pending' WHERE component=?`, FedRows)
	row := lantern("r", "Harbor.Lights.S01E01.1080p.WEB-DL-GRP")
	x.brings(t, false, row)
	x.s.d.Feeds = pollFeeds{x.f, func() { t.Error("a feed was polled") }}
	if err := errors.Join(x.s.Cycle(t.Context()), x.s.prune(t.Context())); err != nil {
		t.Fatal(err)
	}
	if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_items WHERE feed_keys=0`); n != 1 {
		t.Errorf("%d rows", n)
	}
	x.unknown(t, "before the tables")
	if err := x.s.notePrivate(t.Context(), []string{row.InfoHash}); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Errorf("a private hash that is not stored: %v", err)
	}
	x.exec(t, `UPDATE schema_migrations SET component=? WHERE component='pending'`, FedRows)
	x.s.d.Feeds = x.f
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := x.found(t, 10, fedKeys("Harbor Lights")...); len(got) != 1 {
		t.Errorf("once they are there: %+v", got)
	}
}

// failingFeeds fail after they saw a private row.
type failingFeeds struct {
	*fakeFeeds
	hash string
}

func (f failingFeeds) Recent(ctx context.Context, _ string, _, _ int) ([]core.Release, error) {
	core.NotePrivateHashes(ctx, []string{f.hash})
	return nil, errors.New("the page ended half way")
}

// A torrent that was private on a page that failed is so after a start.
func TestPrivateOnAFailedPage(t *testing.T) {
	x := setup(t)
	t.Cleanup(core.ForgetPrivateHashes)
	row := lantern("r", "Paper.Lanterns.S01E01.1080p.WEB-DL-GRP")
	x.s.d.Feeds = failingFeeds{x.f, row.InfoHash}
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	core.ForgetPrivateHashes()
	x.brings(t, true, row)
	if got := x.found(t, 10, fedKeys("Paper Lanterns")...); !got["r"].Private {
		t.Errorf("%+v", got)
	}
}

// A page that does not follow the one before is kept although the feed is read
// from its start again, and so is what its source says of the audio.
func TestPageWithoutItsBoundaryIsKept(t *testing.T) {
	x := setup(t)
	page := func(name string, n int) (out []core.Release) {
		for i := range n {
			r := lantern(fmt.Sprint(name, i), fmt.Sprintf("Paper.Lanterns.S01E%02d.1080p.WEB-DL-GRP", i%20+1))
			r.PubDate = x.now
			out = append(out, r)
		}
		return out
	}
	x.f.pages = [][]core.Release{page("a", 100), page("b", 100)}
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	lost := lantern("lost", "Harbor.Lights.S01E01.1080p.WEB-DL-GRP")
	lost.PubDate, lost.Info.Languages = x.now, []string{"French"}
	c, err := x.s.feedState(t.Context(), x.f.sources[0])
	if err != nil {
		t.Fatal(err)
	}
	x.exec(t, `UPDATE availability_feeds SET catchup_target='gone',catchup_tail='not there',catchup_offset=99,gap=1`)
	x.f.pages = [][]core.Release{append(page("c", 99), lost)}
	x.now = x.now.Add(2 * time.Minute)
	if err := x.s.syncFeed(t.Context(), x.f.sources[0], false); err != nil {
		t.Fatalf("%v, was %+v", err, c)
	}
	if got := x.found(t, 10, fedKeys("Harbor Lights")...); len(got) != 1 || !slices.Contains(got["lost"].Info.Languages, "french") {
		t.Errorf("%+v", got)
	}
}

// What a cached search has of a source as it was does not replace what the
// feed brought since.
func TestStaleSearchReplacesNothing(t *testing.T) {
	x := setup(t)
	before := x.f.sources[0]
	x.f.sources[0].Generation = "two"
	row := lantern("r", "Paper.Lanterns.S01E01.1080p.WEB-DL-GRP")
	x.brings(t, true, row)
	row.Size = 7
	if err := x.s.retainFeed(t.Context(), before, []core.Release{row, lantern("s", "Paper.Lanterns.S01E02.1080p.WEB-DL-GRP")}); err != nil {
		t.Fatal(err)
	}
	if got := x.found(t, 10, fedKeys("Paper Lanterns")...); len(got) != 1 || got["r"].Size != 1000 {
		t.Errorf("%+v", got)
	}
}

// When a feed listed a row first is remembered, whatever lists it later; a cached
// search is no feed. Of a row from before the update it is when it was listed last.
func TestFirstListing(t *testing.T) {
	x := setup(t)
	row, start := lantern("r", "Paper.Lanterns.S01E01.1080p.WEB-DL-GRP"), x.now
	first := func(what string, want time.Time) {
		t.Helper()
		rows, _, err := x.s.FedRows(t.Context(), fedKeys("Paper Lanterns"), nil, 10)
		if err != nil || len(rows) != 1 || rows[0].First.Unix() != want.Unix() {
			t.Errorf("%s: %+v, %v", what, rows, err)
		}
	}
	x.brings(t, false, row)
	x.now = start.Add(time.Hour)
	x.brings(t, true, row)
	first("a feed after a search", start.Add(time.Hour))
	x.now = start.Add(48 * time.Hour)
	x.brings(t, true, row)
	x.brings(t, false, row)
	x.f.sources[0].Generation = "two"
	row.Size++
	x.brings(t, true, row)
	first("listed again, also by the source as it is now", start.Add(time.Hour))
	x.asBefore(t)
	if ok, err := x.s.keyRows(t.Context()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	first("after an update", start.Add(48*time.Hour))
}

// Of a release that a page lists twice the last counts.
func TestPageListsOneTwice(t *testing.T) {
	x := setup(t)
	x.brings(t, true, lantern("r", "Harbor.Lights.S01E01.1080p.WEB-DL-GRP"), lantern("s", "Paper.Lanterns.S01E02.1080p.WEB-DL-GRP"), lantern("r", "Paper.Lanterns.S01E01.1080p.WEB-DL-GRP"))
	if got, other := x.found(t, 10, fedKeys("Paper Lanterns")...), x.found(t, 10, fedKeys("Harbor Lights")...); len(got) != 2 || len(other) != 0 {
		t.Errorf("%+v and %+v", got, other)
	}
}

// A backup has the rows with their keys, and the private hashes.
func TestFedRowsAreRestored(t *testing.T) {
	x := setup(t)
	row := lantern("r", "Paper.Lanterns.S01E01.1080p.WEB-DL-GRP")
	x.brings(t, true, row)
	x.brings(t, false, lantern("s", "Paper.Lanterns.S01E02.1080p.WEB-DL-GRP"))
	if err := x.s.notePrivate(t.Context(), []string{row.InfoHash}); err != nil {
		t.Fatal(err)
	}
	var dump bytes.Buffer
	if err := store.ExportLogical(t.Context(), x.s.db, &dump); err != nil {
		t.Fatal(err)
	}
	db := store.OpenTest(t)
	if err := store.ImportLogical(t.Context(), db, &dump); err != nil {
		t.Fatal(err)
	}
	restored := setup(t)
	restored.s.db = db
	if got := restored.found(t, 10, fedKeys("Paper Lanterns")...); len(got) != 1 || !got["r"].Private {
		t.Errorf("%+v", got)
	}
	if n := restored.count(t, `SELECT COUNT(*) FROM availability_feed_items WHERE feed_searched=1`); n != 1 {
		t.Errorf("%d rows of a search", n)
	}
}

// Every statement of a page, the keying, the prune and a look finds its rows by an
// index, among 60,000 rows with 250,000 keys, on both databases.
func TestFedRowPlans(t *testing.T) {
	x := setup(t)
	postgres := store.DialectOf(x.s.db) == store.Postgres
	x.brings(t, true, lantern("a", "Paper.Lanterns.S01E01-GRP"))
	raw, err := x.s.encode(lantern("n", "Harbor.Lights.S01E01-GRP"))
	if err != nil {
		t.Fatal(err)
	}
	many := func(n int) string {
		return `WITH RECURSIVE n(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM n WHERE n<` + fmt.Sprint(n) + `) `
	}
	x.exec(t, many(60000)+`INSERT INTO availability_feed_items(id,source_id,generation,match_title,payload,seen_at,feed_searched,feed_keys,feed_first_at) SELECT 'n'||n,'f','one','x',CAST(? AS TEXT),n,n%2,1-n%2,n*(1-n%2) FROM n`, raw)
	x.exec(t, many(250000)+`INSERT INTO availability_feed_keys(key,id,source_id) SELECT 'k'||(n/3),'n'||(n%60000+1),'f' FROM n`)
	x.exec(t, many(20000)+`INSERT INTO availability_private_hashes(hash,seen_at) SELECT 'h'||n,n FROM n`)
	give := func(n, each int) (args []any) {
		for i := range n {
			args = append(args, []any{fmt.Sprint("n", 100*i+2), "f", "digest"}[:each]...)
		}
		return args
	}
	keys := func(n int, after string) (args []any) {
		for i := range n {
			args = append(args, fmt.Sprint("k", 1000*i+5))
		}
		return append(args, after, "f", 256)
	}
	var gone []any
	for i := range 40 {
		gone = append(gone, fmt.Sprint("k", i), fmt.Sprint("n", i), "f")
	}
	type statement struct {
		name, query string
		args        []any
		given       bool // rows or keys, which it has to look up one by one
	}
	statements := []statement{
		{"is one without keys", unkeyedOneSQL, []any{1}, false},
		{"those without keys", unkeyedSQL, []any{1, 200}, false},
		{"the keys of rows", feedKeysOfSQL(100), give(100, 2), true},
		{"dropped keys", dropKeysSQL(40), gone, true},
		{"rows get their keys", setKeyedSQL(200), give(200, 3), true},
		{"expired rows", expiredSQL, []any{100}, false},
		{"rows over the limit", overLimitSQL, []any{0, 29000}, false},
		{"deleted rows", deleteRowsSQL(500), append(give(500, 2), 70000, 0, 1), true},
		{"private hashes", privateHashesSQL(2), []any{"h5", "none"}, true},
		{"the next private hashes", nextPrivateSQL, []any{"h5", 100}, true},
		{"a look", fedRowsSQL(5), keys(5, ""), true},
		{"a look with many names", fedRowsSQL(40), keys(40, ""), true},
		{"its next page", fedRowsSQL(40), keys(40, "n3"), true},
		{"new rows", fedSinceSQL, []any{100, 100, "n1", "f", 256}, false},
		// With something newer the first row ends it, however it is read.
		{"whether there are any, and none is", broughtSQL, []any{int64(1) << 40}, false},
	}
	// What is given, and what keys led to, is read as a whole. A search for all
	// that is older, or has no keys, is as bad for a few rows as reading them all.
	explain, bad, walks := `EXPLAIN QUERY PLAN `, regexp.MustCompile(`^SCAN (availability_\w+|[a-z])\b`), regexp.MustCompile(`^SEARCH (availability_\w+|[a-z]) .*\((feed_keys|feed_searched|feed_first_at|seen_at)\b`)
	if postgres {
		explain, bad, walks = `EXPLAIN `, regexp.MustCompile(`Seq Scan on availability`), regexp.MustCompile(`availability_feed_items_(kind|seen|first|unkeyed)|availability_feed_match`)
		statements = append(statements, statement{"locked rows", lockRowsSQL(500), give(500, 2), true})
	}
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			x.exec(t, `ANALYZE`)
		} else if postgres {
			continue // it knows nothing of the tables yet
		}
		for _, q := range statements {
			plan, err := x.s.db.QueryContext(t.Context(), explain+q.query, q.args...)
			if err != nil {
				t.Fatal(q.name, err)
			}
			for plan.Next() {
				var line string
				var a, b, c int
				if postgres {
					err = plan.Scan(&line)
				} else {
					err = plan.Scan(&a, &b, &c, &line)
				}
				if err != nil {
					t.Fatal(err)
				}
				// The keys lead to a title's rows, not the rows to their keys.
				if bad.MatchString(line) || q.given && walks.MatchString(line) || strings.Contains(q.name, "look") && strings.Contains(line, "availability_feed_keys_row") {
					t.Errorf("%s (statistics %t): %s", q.name, analyzed, line)
				}
			}
			plan.Close()
			if err := plan.Err(); err != nil {
				t.Fatal(q.name, err)
			}
		}
	}
	got, _, err := x.s.FedRows(t.Context(), append(fedKeys("Paper Lanterns"), "k5"), nil, 10)
	if err != nil || len(got) != 4 {
		t.Errorf("%d rows, %v", len(got), err)
	}
}

// A row that is listed again, or that a feed brings, after it was chosen to go
// stays.
func TestPruneLooksAgain(t *testing.T) {
	x := setup(t)
	old := x.now
	x.brings(t, false, lantern("again", "Paper.Lanterns.S01E01-GRP"), lantern("fed", "Paper.Lanterns.S01E02-GRP"), lantern("gone", "Paper.Lanterns.S01E03-GRP"))
	x.now = old.Add(time.Hour)
	x.brings(t, false, lantern("again", "Paper.Lanterns.S01E01-GRP"))
	x.now = old
	x.brings(t, true, lantern("fed", "Paper.Lanterns.S01E02-GRP"))
	rows := []core.FeedPlace{{ID: "again", Source: "f"}, {ID: "fed", Source: "f"}, {ID: "gone", Source: "f"}}
	x.exec(t, deleteRowsSQL(3), append(placeArgs(rows), old.Unix(), 1, 1)...)
	if n := x.count(t, `SELECT COUNT(*) FROM availability_feed_items WHERE id IN ('again','fed')`); n != 2 || x.count(t, `SELECT COUNT(*) FROM availability_feed_items`) != 2 {
		t.Errorf("%d of the two that stay are left", n)
	}
}

// Rows are told in the order in which feeds listed them first, also many of one
// second, with their keys. Listing one again makes no news of it, and what a
// cached search has is none.
func TestFedSince(t *testing.T) {
	x := setup(t)
	start := x.now
	var all []core.Release
	for n := range 3 {
		var page []core.Release
		for e := 1; e <= 5; e++ {
			page = append(page, lantern(fmt.Sprintf("r%d-%d", n, e), fmt.Sprintf("Paper.Lanterns.S0%dE%02d.1080p.WEB-DL-GRP", n+1, e)))
		}
		x.brings(t, true, page...)
		x.now, all = x.now.Add(time.Minute), append(all, page...)
	}
	x.brings(t, true, all...)
	x.brings(t, false, lantern("searched", "Paper.Lanterns.S09E01.1080p.WEB-DL-GRP"))
	nameless := core.Release{ID: "zz", TitleIDs: core.IDs{TVDB: 5}, Name: ""}
	x.brings(t, true, nameless)
	x.exec(t, `DELETE FROM availability_feed_keys WHERE id='zz'`)
	read := func(from time.Time, n int) (ids []string) {
		t.Helper()
		for after := (core.FeedMark{First: from}); ; {
			rows, err := x.s.FedSince(t.Context(), after, n)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				after, ids = r.FeedMark, append(ids, r.ID)
				if want := fedKeys("Paper Lanterns"); r.ID != "zz" && !slices.Equal(r.Keys, want) || r.ID == "zz" && len(r.Keys) != 0 || r.Source != "f" {
					t.Errorf("%+v", r)
				}
			}
			if len(rows) < n {
				return ids
			}
		}
	}
	for _, n := range []int{2, 5, 100} {
		if ids := read(start.Add(-time.Hour), n); len(ids) != 16 || !slices.IsSorted(ids) {
			t.Errorf("by pages of %d: %v", n, ids)
		}
	}
	if ids := read(start.Add(time.Minute), 100); len(ids) != 11 || ids[0] != "r1-1" {
		t.Errorf("from the second page on: %v", ids)
	}
}

// A cycle in which feeds list something new is told of once, whatever they list
// again.
func TestFeedsBroughtIsTold(t *testing.T) {
	x := setup(t)
	told := 0
	x.s.d.FeedsBrought = func(context.Context) { told++ }
	page := []core.Release{lantern("a", "Paper.Lanterns.S01E01-GRP"), lantern("b", "Paper.Lanterns.S01E02-GRP")}
	for _, c := range []struct {
		name string
		page []core.Release
		want int
	}{{"a first page", page, 1}, {"the same page", page, 0}, {"nothing", nil, 0}, {"one more", append(page, lantern("c", "Paper.Lanterns.S01E03-GRP")), 1}} {
		told, x.f.pages = 0, [][]core.Release{c.page}
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		if told != c.want {
			t.Errorf("%s: told %d times, want %d", c.name, told, c.want)
		}
		x.now = x.now.Add(2 * time.Hour)
	}
}

package resolver

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// sourcedVersions are what a further version can say of its sources beside a first one that
// takes torrents of the open tracker alone, and who may be asked for it then: with the profile
// of the first, which may use all three, and with one that may use the news place and the
// special tracker.
var sourcedVersions = []struct {
	name        string
	own         *core.ReleaseSources
	same, other string
}{
	{"as at home", nil, "tor", ""},
	{"debrid", sources(core.SourcesDebrid), "tor vip", "vip"},
	{"usenet", sources(core.SourcesUsenet), "nzb", "nzb"},
	{"one indexer", sources("", "vip"), "vip", "vip"},
	{"as the profile", &core.ReleaseSources{}, "nzb tor vip", "nzb vip"},
}

// newSourcedHouse has titles kept at home and in "far", which has these sources, and lists for
// each indexer a release of its own by this name.
func newSourcedHouse(t *testing.T, own *core.ReleaseSources, name string) *sourceHouse {
	h := newSourceHouse(t, func(c *config.Config) {
		first := c.Quality.Profiles[0]
		for name, of := range map[string][]string{"home": {"tor", "nzb", "vip"}, "away": {"nzb", "vip"}} {
			p := first
			p.Name, p.Sources = name, sources("", of...)
			c.Quality.Profiles = append(slices.Clone(c.Quality.Profiles), p)
		}
		c.Keep = config.Keep{Enabled: true, Versions: []config.KeepVersion{
			{ID: config.KeepVersionHousehold, Sources: sources(core.SourcesDebrid, "tor")}, {ID: "v_same", Name: "Same", Profile: "home", Sources: own}, {ID: "v_other", Name: "Other", Profile: "away", Sources: own}}}
	})
	h.keepMayFetch = func(core.Release) bool { return true }
	for _, id := range []string{"nzb", "tor", "vip"} {
		h.titles[id] = strings.ReplaceAll(name, "GRP", strings.ToUpper(id))
	}
	return h
}

func whose(rows []core.Release) string {
	var out []string
	for _, r := range rows {
		out = append(out, r.IndexerID)
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), " ")
}

func union(a, b string) string {
	both := append(strings.Fields(a), strings.Fields(b)...)
	slices.Sort(both)
	return strings.Join(slices.Compact(both), " ")
}

// A search is for all versions at once, asks each source once, and each version has of it what
// its own sources list, also beside one with the same profile.
func TestVersionsHaveSourcesOfTheirOwn(t *testing.T) {
	first := core.KeepAsker{Profile: "home"}
	for _, tc := range sourcedVersions {
		for _, v := range []struct {
			as   core.KeepAsker
			want string
		}{{core.KeepAsker{Version: "v_same", Profile: "home"}, tc.same}, {core.KeepAsker{Version: "v_other", Profile: "away"}, tc.other}} {
			t.Run(tc.name+" with the profile "+v.as.Profile, func(t *testing.T) {
				is := func(what, got, want string) {
					t.Helper()
					if got != want {
						t.Errorf("%s: %q, want %q", what, got, want)
					}
				}
				h := newSourcedHouse(t, tc.own, "The.Signal.1999.1080p.WEB-DL.H264-GRP")
				film := matrixTitle()
				now := time.Now()
				one, err := h.ReviewVersionForKeep(t.Context(), film, core.KeepRound{KeepAsker: first, Now: now, Due: []core.KeepVersion{{KeepAsker: v.as}}})
				if err != nil || !slices.Equal(one.Serves, []core.KeepAsker{v.as}) {
					t.Errorf("served %v, %v", one.Serves, err)
				}
				is("asked for a film", h.whom(), union("tor", v.want))
				requests := h.requests
				two, err := h.ReviewVersionForKeep(t.Context(), film, core.KeepRound{KeepAsker: v.as, Now: now})
				if err != nil {
					t.Error(err)
				}
				is("the first has", whose(one.Eligible), "tor")
				is("the further one has", whose(two.Eligible), v.want)
				if h.requests != requests || requests != len(strings.Fields(union("tor", v.want))) {
					t.Errorf("%d requests, then %d", requests, h.requests)
				}

				// One that only waits beside widens no search, and has its answer if that asked all its own.
				h = newSourcedHouse(t, tc.own, "The.Signal.1999.1080p.WEB-DL.H264-GRP")
				beside, _ := h.ReviewVersionForKeep(t.Context(), film, core.KeepRound{KeepAsker: first, Now: now, Beside: []core.KeepVersion{{KeepAsker: v.as}}})
				is("asked while it waits beside", h.whom(), "tor")
				if all := v.want == "tor" || v.want == ""; slices.Contains(beside.Serves, v.as) != all || h.KeepCovers([]core.KeepAsker{first}, v.as) != all {
					t.Errorf("it was served: %v, covered: %v, want %v", beside.Serves, h.KeepCovers([]core.KeepAsker{first}, v.as), all)
				}

				// What another version has already can serve too, whichever indexer it is from: only the kind counts.
				held := core.Release{Protocol: core.ProtocolTorrent, InfoHash: strings.Repeat("a", 40), ID: "held", IndexerID: "gone", Name: "The.Signal.1999.1080p.WEB-DL.H264-GRP", Size: 8e9}
				if rows, err := h.RankHeldForKeep(t.Context(), film, v.as, []core.Release{held}); err != nil || (len(rows) == 1) != (tc.name != "usenet") {
					t.Errorf("a torrent of another version: %v, %v", rows, err)
				}
				held.Protocol = core.ProtocolUsenet
				if may, err := h.KeepWithinLimits(film, v.as, held); err != nil || may != (tc.name != "as at home" && tc.name != "debrid") {
					t.Errorf("an NZB of another version: %v, %v", may, err)
				}

				h = newSourcedHouse(t, tc.own, "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP")
				both := []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), KeepAsker: first}, {Title: lanternEpisode(2, 1), KeepAsker: v.as}}
				season, err := reviewSeason(t.Context(), h, both)
				if err != nil {
					t.Fatal(err)
				}
				is("asked for a season", h.whom(), union("tor", v.want))
				is("the first has of the season", whose(season[0].Eligible), "tor")
				is("the further one has of the season", whose(season[1].Eligible), v.want)

				var fed []core.Release
				for i, id := range []string{"nzb", "tor", "vip"} {
					r := lanternRow(id, h.titles[id], 2000)
					if r.IndexerID = id; i == 0 {
						r = rel(id, h.titles[id], 2000)
						r.IndexerID, r.NZBURL = id, "https://nzb.invalid/get/1"
					}
					if fed = append(fed, r); h.FeedSources().MayAsk(core.IndexerSource{ID: id, Protocol: r.Protocol, OnlyChosen: id == "vip"}) != (id != "vip" || strings.Contains(tc.same+tc.other, id)) {
						t.Errorf("the feed of %s is read: %v", id, id == "vip")
					}
				}
				rows := h.RankFedForKeep(t.Context(), both, fed, never)
				is("the first has of the feeds", whose(rows[0].Eligible), "tor")
				is("the further one has of the feeds", whose(rows[1].Eligible), v.want)
				if who := h.whom(); who != "" {
					t.Errorf("%s asked for what feeds brought", who)
				}
				if nobody := h.KeepNobodyServes(v.as); nobody != (v.want == "") || h.KeepNobodyServes(first) {
					t.Errorf("nobody to ask: %v", nobody)
				}
			})
		}
	}
}

// Two indexers that list the same torrent are one release, and each version may take it if one
// of the two is its own.
func TestSameTorrentForVersions(t *testing.T) {
	h := newSourcedHouse(t, sources("", "vip"), "The.Signal.1999.1080p.WEB-DL.H264-GRP")
	h.sameAs["vip"] = "tor"
	first, far := core.KeepAsker{Profile: "home"}, core.KeepAsker{Version: "v_same", Profile: "home"}
	now := time.Now()
	one, err := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: first, Now: now, Due: []core.KeepVersion{{KeepAsker: far}}})
	two, err2 := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: far, Now: now})
	if err != nil || err2 != nil || len(one.Eligible) != 1 || len(two.Eligible) != 1 || one.Eligible[0].InfoHash != two.Eligible[0].InfoHash || h.requests != 2 {
		t.Errorf("%v and %v after %d requests, %v %v", one.Eligible, two.Eligible, h.requests, err, err2)
	}
}

// The feed of an indexer that serves only where it is chosen is read if a further version alone
// has it, and a version that is gone goes by the first one.
func TestFeedsOfAFurtherVersion(t *testing.T) {
	vip := core.IndexerSource{ID: "vip", Protocol: core.ProtocolTorrent, OnlyChosen: true}
	for _, chosen := range []bool{false, true} {
		h := newSourceHouse(t, func(c *config.Config) {
			v := config.KeepVersion{ID: "v_1", Name: "Far", Profile: c.Quality.Profiles[0].Name}
			if chosen {
				v.Sources = sources("", "vip")
			}
			c.Keep = config.Keep{Enabled: true, Versions: []config.KeepVersion{{ID: config.KeepVersionHousehold}, v}}
		})
		profile := h.cfg.Quality.Profiles[0].Name
		if got := h.FeedSources().MayAsk(vip); got != chosen {
			t.Errorf("chosen %v, read %v", chosen, got)
		}
		_, _ = h.ReviewForKeep(t.Context(), matrixTitle(), core.KeepAsker{Version: "v_gone", Profile: profile})
		gone := h.whom()
		if _, _ = h.ReviewForKeep(t.Context(), matrixTitle(), core.KeepAsker{Profile: profile}); strings.Contains(gone, "vip") || gone == "" {
			t.Errorf("for a version that is gone %q is asked", gone)
		}
	}
}

// One indexer is asked once for a title, for however many versions it is ranked.
func TestOneIndexerIsAskedOnceForVersions(t *testing.T) {
	for _, does := range []string{"rows", "empty", "fails"} {
		for _, id := range kindsOfSource[:5] {
			h := newKindsHouse(t, does)
			h.cfg.Keep.Versions = []config.KeepVersion{{ID: "v_1", Name: "Far", Profile: "small", Sources: sources("", id)}}
			h.UpdateConfig(h.cfg)
			ctx, answers := core.WithSourceAnswers(core.WithSlowList(core.WithOnlyIndexer(core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep), id)))
			of := []core.KeepAsker{{Profile: "all"}, {Profile: "small"}, {Version: "v_1", Profile: "small"}, {Profile: "gone"}}
			got, err := h.ReviewVersionsForKeep(ctx, matrixTitle(), of)
			if err != nil || len(got) != len(of) || !errors.Is(got[3].Err, ErrUnknownProfile) {
				t.Fatalf("%s: %+v, %v", id, got, err)
			}
			n := len(got[0].Eligible)
			if (n > 0) != (does == "rows") {
				t.Errorf("%s with %s: %d releases", id, does, n)
			}
			for _, r := range got[:3] {
				if silent := does == "fails"; errors.Is(r.Err, core.ErrSourceUnavailable) != silent || len(r.Eligible) != n || answers.Answered() == silent || !answers.Noted() {
					t.Errorf("%s with %s: %d releases, %v, answered %v", id, does, len(r.Eligible), r.Err, answers.Answered())
				}
			}
			if h.sent[id] != 1 || len(h.keepRounds.last) != 0 {
				t.Errorf("%s with %s: %d requests, %d rounds", id, does, h.sent[id], len(h.keepRounds.last))
			}
		}
	}
}

// A version whose own source does not answer has no answer, for a film as for a season, whatever
// that of the other one found: nothing of it is counted, listed or ruled out for this one.
func TestOneVersionsSourceFails(t *testing.T) {
	first, far := core.KeepAsker{Profile: "home"}, core.KeepAsker{Version: "v_same", Profile: "home"}
	for _, down := range []string{"vip", "tor"} {
		silent, heard := far, first
		if down == "tor" {
			silent, heard = first, far
		}
		says := func(what string, own, other core.KeepReview, ownErr, otherErr error) {
			t.Helper()
			if own.Verdict(ownErr) != core.KeepReviewNoAnswer || own.IndexerRows+len(own.Eligible)+len(own.RuledOut) != 0 {
				t.Errorf("%s fails, %s: the one that asked it has %d rows, %d releases, %v ruled out, %v", down, what, own.IndexerRows, len(own.Eligible), own.RuledOut, ownErr)
			}
			if other.Verdict(otherErr) != core.KeepReviewComplete || other.IndexerRows != 1 || len(other.Eligible) != 1 || len(other.RuledOut) != 0 {
				t.Errorf("%s fails, %s: the other has %d rows, %d releases, %v ruled out, %v", down, what, other.IndexerRows, len(other.Eligible), other.RuledOut, otherErr)
			}
		}
		h := newSourcedHouse(t, sources("", "vip"), "The.Signal.1999.1080p.WEB-DL.H264-GRP")
		h.down = down
		now := time.Now()
		other, otherErr := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: heard, Now: now, Due: []core.KeepVersion{{KeepAsker: silent}}})
		own, ownErr := h.ReviewVersionForKeep(t.Context(), matrixTitle(), core.KeepRound{KeepAsker: silent, Now: now})
		says("a film", own.KeepReview, other.KeepReview, ownErr, otherErr)

		h = newSourcedHouse(t, sources("", "vip"), "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP")
		h.down = down
		season, err := reviewSeason(t.Context(), h, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), KeepAsker: silent}, {Title: lanternEpisode(2, 1), KeepAsker: heard}})
		if err != nil {
			t.Fatal(err)
		}
		says("a season", season[0].KeepReview, season[1].KeepReview, season[0].Err, season[1].Err)
		if !season[0].Silent || season[1].Silent {
			t.Errorf("%s fails: silent %v and %v", down, season[0].Silent, season[1].Silent)
		}
	}
}

// The sources of a version change while its own indexer fails and that of the other answers. What
// this one found was never asked for the version, so it has no answer, as before the change.
func TestSourcesChangeDuringASearch(t *testing.T) {
	first, far := core.KeepAsker{Profile: "home"}, core.KeepAsker{Version: "v_same", Profile: "home"}
	house := func(name string) *sourceHouse {
		h := newSourcedHouse(t, sources("", "vip"), name)
		h.down = "vip"
		cfg := h.cfg
		cfg.Keep.Versions = slices.Clone(cfg.Keep.Versions)
		cfg.Keep.Versions[1].Sources = sources("", "tor")
		var once sync.Once
		h.during = func() { once.Do(func() { h.UpdateConfig(cfg) }) }
		return h
	}
	is := func(what string, own, other core.KeepReview, ownErr, otherErr error) {
		t.Helper()
		if v := own.Verdict(ownErr); v != core.KeepReviewNoAnswer && v != core.KeepReviewFailed || own.Ranked && ownErr == nil || own.IndexerRows+len(own.Eligible)+len(own.RuledOut) != 0 {
			t.Errorf("%s: the changed one has %+v, %v", what, own, ownErr)
		}
		if other.Verdict(otherErr) != core.KeepReviewComplete || len(other.Eligible) != 1 {
			t.Errorf("%s: the other has %+v, %v", what, other, otherErr)
		}
	}
	h := house("Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP")
	season, err := reviewSeason(t.Context(), h, []core.KeepSeasonEpisode{{Title: lanternEpisode(2, 1), KeepAsker: far}, {Title: lanternEpisode(2, 1), KeepAsker: first}})
	if err != nil {
		t.Fatal(err)
	}
	is("a season", season[0].KeepReview, season[1].KeepReview, season[0].Err, season[1].Err)
	if !season[0].Silent {
		t.Error("the changed one of the season is not silent")
	}

	h = house("The.Signal.1999.1080p.WEB-DL.H264-GRP")
	found, err := h.ReviewVersionsForKeep(t.Context(), matrixTitle(), []core.KeepAsker{far, first})
	if err != nil {
		t.Fatal(err)
	}
	is("a film", found[0].KeepReview, found[1].KeepReview, found[0].Err, found[1].Err)
}

// Before anything is sent for a release its version is asked once more, by the settings of now:
// the kind and the indexer, which has to be switched on, and so for a release that was stored.
func TestMayStillCome(t *testing.T) {
	first, far := core.KeepAsker{Profile: "home"}, core.KeepAsker{Version: "v_same", Profile: "home"}
	for _, tc := range []struct {
		name     string
		change   func(c *config.Config)
		from     string // the indexer
		usenet   bool
		one, two bool // the first may have it, and the further one
	}{
		{name: "its own tracker", from: "vip", two: true},
		{name: "that of the first", from: "tor", one: true},
		{name: "of no indexer", from: "", one: true, two: true},
		{name: "of the library", from: "vault", one: true, two: true},
		{name: "an NZB that is there", from: "vault", usenet: true, two: true},
		{name: "one that is gone", from: "gone"},
		{name: "one that was switched off", from: "vip", change: func(c *config.Config) { c.Indexers[2].Enabled = false }},
		{name: "one that was deleted", from: "vip", change: func(c *config.Config) { c.Indexers = c.Indexers[:2] }},
		{name: "another choice since", from: "vip", change: func(c *config.Config) { c.Keep.Versions[1].Sources = sources(core.SourcesUsenet) }},
		{name: "as at home since", from: "tor", one: true, two: true, change: func(c *config.Config) { c.Keep.Versions[1].Sources = nil }},
		{name: "a version that is gone", from: "tor", one: true, two: true, change: func(c *config.Config) { c.Keep.Versions = c.Keep.Versions[:1] }},
	} {
		h := newSourcedHouse(t, sources("", "vip"), "")
		if h.cfg.Keep.Versions[0].Sources = sources(core.SourcesDebrid); tc.change != nil {
			tc.change(&h.cfg)
		}
		h.cfg.Keep.Versions[0].Sources.Indexers = []string{"tor"}
		h.UpdateConfig(h.cfg)
		h.indexed.Reload(h.cfg.Indexers)
		rel := core.Release{Protocol: core.ProtocolTorrent, IndexerID: tc.from, ID: "one", InfoHash: strings.Repeat("a", 40), Name: "The.Signal.1999.1080p.WEB-DL.H264-GRP", Size: 8e9}
		if tc.usenet {
			rel.Protocol, rel.InfoHash = core.ProtocolUsenet, ""
		}
		for as, want := range map[core.KeepAsker]bool{first: tc.one, far: tc.two} {
			if got := h.KeepMayCome(matrixTitle().Key, as, rel); got != want {
				t.Errorf("%s, version %q: %v, want %v", tc.name, as.Version, got, want)
			}
			if rows, err := h.OfferedForKeep(t.Context(), matrixTitle(), as, rel); err != nil || !tc.usenet && (len(rows) == 1) != want || !want && len(rows) != 0 {
				t.Errorf("%s, version %q: offered %v, %v, want %v", tc.name, as.Version, rows, err, want)
			}
		}
		if h.KeepMayCome(matrixTitle().Key, core.KeepAsker{Profile: "no such"}, rel) {
			t.Errorf("%s: for a profile that is not there", tc.name)
		}
	}
}

// The one question for all versions is one of the indexer's day too, as it is written down, also
// at one whose empty answer nobody remembers.
func TestOneIndexerIsChargedOnce(t *testing.T) {
	for _, id := range []string{"tracker", "site", "addon"} {
		db := store.OpenTest(t)
		h := newStoredKindsHouse(t, db, "empty")
		h.cfg.Keep.Versions = []config.KeepVersion{{ID: "v_1", Name: "Far", Profile: "small", Sources: sources("", id)}}
		h.UpdateConfig(h.cfg)
		ctx := core.WithOnlyIndexer(core.WithIndexerPurpose(core.WithKeptBackground(t.Context()), core.IndexerPurposeKeep), id)
		if _, err := h.ReviewVersionsForKeep(ctx, matrixTitle(), []core.KeepAsker{{Profile: "all"}, {Profile: "small"}, {Version: "v_1", Profile: "small"}}); err != nil {
			t.Fatal(err)
		}
		var written int
		if err := db.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(count),0) FROM newznab_request_usage WHERE indexer_id=? AND kind='search'`, id).Scan(&written); err != nil {
			t.Fatal(err)
		}
		if written != 1 || h.sent[id] != 1 {
			t.Errorf("%s: %d requests are written down, %d sent", id, written, h.sent[id])
		}
	}
}

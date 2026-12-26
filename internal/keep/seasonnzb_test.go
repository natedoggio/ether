package keep

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What comes next for a season in a household that saves NZBs: beside debrid accounts, and
// with nothing else. The two wait for different things.
func TestNextStepWithNZBs(t *testing.T) {
	const day = 24 * time.Hour
	in := func(d time.Duration) int64 { return ms(testEpoch.Add(d)) }
	key := func(name string) string { return nzbKey + "news:" + name }
	saves := func(f *seasonFacts) { f.nzbs = true }
	alone := func(f *seasonFacts) { f.adds, f.nzbs = false, true }
	full := func(f *seasonFacts) { f.nzbs, f.paused = true, testEpoch.Add(6*time.Hour) }
	closed := func(f *seasonFacts) { f.nzbs, f.indexers = true, closedUntil(testEpoch.Add(5*time.Hour)) }
	unread := func(f *seasonFacts) { f.nzbs, f.unread = true, testEpoch.Add(time.Hour) }
	of := func() *seasonCase { return newSeasonCase().also(saves) }
	unproven := func(name string, episodes ...core.RatingKey) seasonSend {
		return seasonSend{Content: key(name), Saved: true, Unproven: episodes}
	}
	refuse := func(episode int, name string) func(*seasonFacts) {
		return func(f *seasonFacts) {
			f.refusals = Refusals{refused: func(k core.RatingKey, r core.Release, _ time.Time) bool {
				return k == core.RatingKey(episode) && r.Protocol == core.ProtocolUsenet && r.IndexerID == "news" && r.GUID == name
			}}
		}
	}
	busy := func(torrents, nzbs bool) func(*seasonFacts) {
		return func(f *seasonFacts) { f.busy = kinds{torrents, nzbs} }
	}
	held := func(d time.Duration) seasonSend {
		return seasonSend{Content: key("nzb1"), Until: in(d), Waits: true, Saved: true}
	}
	stored := func(name string) func(*seasonFacts) {
		return func(f *seasonFacts) { f.stored = map[string]bool{key(name): true} }
	}
	for _, tc := range []struct {
		name string
		c    *seasonCase
		want string
	}{
		// Which comes first.
		{"as good as a torrent", of().missing(1, 1, "nzb1:2 a:2"), "get a by 1 for 1"},
		{"better than the torrent", of().missing(1, 1, "nzb1:3 a:2 nzb2:2 nzb3:3"), "get nzb1 or nzb3 by 1 for 1"},
		{"the torrent is better", of().missing(1, 1, "nzb1:1 a:2"), "get a by 1 for 1"},
		{"an NZB alone", of().missing(1, 1, "nzb1:1").missing(2, 2, "a:2"), "get nzb1 by 1 for 1"},
		{"the torrent was refused", of().missing(1, 1, "a:2 nzb1:1").sent(seasonSend{Content: "a", Refused: true}), "get nzb1 by 1 for 1"},
		{"the NZB was refused", of().missing(1, 1, "nzb1:3 a:2 nzb2:1").sent(seasonSend{Content: key("nzb1"), Refused: true}), "get a by 1 for 1"},
		{"another indexer's is another", of().missing(1, 1, "nzb1:3").sent(seasonSend{Content: nzbKey + "other:nzb1", Refused: true}), "get nzb1 by 1 for 1"},
		{"one refused, and not the others", of().missing(1, 1, "nzb1:3 nzb2:3").sent(seasonSend{Content: key("nzb1"), Refused: true}), "get nzb2 by 1 for 1"},
		{"ten at the most", of().missing(1, 1, "nzb1:1 nzb2:1 nzb3:1 nzb4:1 nzb5:1 nzb6:1 nzb7:1 nzb8:1 nzb9:1 nzb10:1 nzb11:1"), "get nzb1 or nzb2 or nzb3 or nzb4 or nzb5 or nzb6 or nzb7 or nzb8 or nzb9 or nzb10 by 1 for 1"},

		// One that nobody can prove comes after all that there is and that is waited for.
		{"nobody can prove it", of().missing(1, 1, "nzb1:3 nzb2:1").sent(unproven("nzb1", 1)), "get nzb2 by 1 for 1"},
		{"nor another one", of().missing(1, 1, "nzb1:3 nzb2:1").sent(unproven("nzb1", 1)).sent(unproven("nzb2", 1)), "get nzb1 or nzb2 by 1 for 1"},
		{"a torrent is there too", of().missing(1, 1, "nzb1:3 a:2").sent(unproven("nzb1", 1)), "get a by 1 for 1"},
		{"a torrent waits for room", of().missing(1, 1, "nzb1:3 a:2").sent(unproven("nzb1", 1)).also(full), "wait 6h0m0s for account"},
		{"it is so for another episode", of().missing(1, 2, "nzbs:2* nzb#:1").sent(unproven("nzbs", 2)), "get nzbs or nzb1 by 1 for 1"},
		{"another version holds a lesser one", of().version(2, 1, 1, "h:2 nzb1:3").sent(unproven("nzb1", 1)).also(func(f *seasonFacts) { f.held, f.holders = []string{"h"}, map[string][]string{"h": {""}} }), "bind 101 to h"},

		// Packs.
		{"a pack", of().missing(1, 9, "nzbs:2* nzb#:2"), "get nzbs or nzb1 by 1 for 1-9"},
		{"a pack at work", of().missing(1, 9, "nzbs:2* nzb#:2").also(func(f *seasonFacts) { f.leads = []seasonLead{{Content: key("nzbs"), Keeps: []int64{1}}} }), "rest add"},
		{"the next episode of it", of().missing(2, 9, "nzbs:2* nzb#:2"), "get nzbs or nzb2 by 2 for 2-9"},
		{"a pack without one of them", of().missing(1, 9, "nzbs:2*").sent(seasonSend{Content: key("nzbs"), Keeps: []int64{1}, Episodes: []core.RatingKey{1}, KeepsUntil: in(day)}), "get nzbs by 2 for 2-9"},
		{"a pack without three of them", of().missing(1, 9, "nzbs:2*").searched(1, 0).sent(seasonSend{Content: key("nzbs"), Keeps: []int64{1, 2, 3}, Episodes: []core.RatingKey{1, 2, 3}, KeepsUntil: in(day)}), "wait 72h0m0s for due"},

		// What each of them waits for.
		{"the accounts are full", of().missing(1, 1, "a:3 nzb1:1").also(full), "get nzb1 by 1 for 1"},
		{"full, and only torrents", of().missing(1, 1, "a:3").also(full), "wait 6h0m0s for account"},
		{"full, and without NZBs", newSeasonCase().missing(1, 1, "a:3 nzb1:1").also(full).also(func(f *seasonFacts) { f.nzbs = false }), "wait 6h0m0s for account"},
		{"full, and nothing found yet", of().missing(1, 1, "").also(full), "search"},
		{"full, and one of them has nothing yet", of().missing(1, 1, "a:3").missing(2, 2, "").also(full), "search"},
		{"ten torrents wait for room", of().missing(1, 1, "a:3 nzb1:1").also(func(f *seasonFacts) {
			for i := range FirstTries {
				f.sends = append(f.sends, seasonSend{Content: fmt.Sprint("r", i), Full: in(6 * time.Hour)})
			}
		}), "get nzb1 by 1 for 1"},
		{"an account cannot be read", of().missing(1, 1, "nzb1:3").also(unread), "wait 1h0m0s for account"},
		{"nor holds that a torrent", of().missing(1, 1, "nzb1:3 a:2").also(unread), "get a by 1 for 1"},
		{"the indexer's day is over", of().missing(1, 3, "nzb#:3").also(closed), "wait 5h0m0s for indexer"},
		{"and a torrent is there", of().missing(1, 1, "nzb1:3 a:2").also(closed), "get a by 1 for 1"},
		{"and the accounts are full", of().missing(1, 1, "nzb1:3 a:2").also(closed).also(full), "wait 5h0m0s for indexer"},
		{"its limits leave Keep nothing", of().missing(1, 1, "nzb1:3").also(func(f *seasonFacts) { f.indexers = map[string]core.KeepIndexer{"news": {Never: true}} }), "search"},
		{"another indexer's day is over", of().missing(1, 1, "nzb1:3").also(func(f *seasonFacts) {
			f.indexers = map[string]core.KeepIndexer{"news": {}, "other": {Until: testEpoch.Add(time.Hour)}}
		}), "get nzb1 by 1 for 1"},

		// Only Usenet, only accounts, neither.
		{"no account", of().missing(1, 1, "a:3 nzb1:1").also(alone), "get nzb1 by 1 for 1"},
		{"no account, and only torrents", of().missing(1, 1, "a:3").searched(1, 0).also(alone), "wait 72h0m0s for due"},
		{"no account, nothing searched", of().missing(1, 3, "").also(alone), "search"},
		{"no provider", newSeasonCase().missing(1, 1, "nzb1:3 a:2"), "get a by 1 for 1"},
		{"neither", newSeasonCase().missing(1, 1, "nzb1:3 a:2").also(func(f *seasonFacts) { f.adds = false }), "rest adds-off"},

		// What a person refuses one episode is still for the others, and each version rests by itself.
		{"refused", of().missing(1, 1, "nzb1:3 nzb2:1").also(refuse(1, "nzb1")), "get nzb2 by 1 for 1"},
		{"stored, and as good as a torrent", of().missing(1, 1, "a:2 nzb1:2").also(stored("nzb1")), "get nzb1 by 1 for 1"},
		{"stored, and its limits leave Keep nothing", of().missing(1, 1, "nzb1:3").also(stored("nzb1")).also(func(f *seasonFacts) { f.indexers = map[string]core.KeepIndexer{"news": {Never: true}} }), "get nzb1 by 1 for 1"},

		// A new post that lacks an article.
		{"a lesser one meanwhile", of().missing(1, 1, "nzb1:3 nzb2:2 a:1").sent(held(90 * time.Minute)), "get nzb2 by 1 for 1"},
		{"a lesser torrent meanwhile", of().missing(1, 1, "nzb1:3 a:1").sent(held(90 * time.Minute)), "get a by 1 for 1"},
		{"nothing else", of().missing(1, 1, "nzb1:3").sent(held(90 * time.Minute)), "wait 1h30m0s for due"},
		{"once it is old", of().missing(1, 1, "nzb1:3 nzb2:2 a:1").sent(held(0)), "get nzb1 or nzb2 by 1 for 1"},

		// A place goes by the best that an episode can have.
		{"no place for a torrent that is better than a stored one", of().missing(1, 1, "a:3 nzb1:2").also(stored("nzb1")).also(busy(true, false)), "in line {true false}"},
		{"no place for an NZB, and a torrent is better", of().missing(1, 1, "a:3 nzb1:2").also(stored("nzb1")).also(busy(false, true)), "get a by 1 for 1"},
		{"a pack at work, refused one of them since", of().missing(1, 2, "nzbs:2* nzb#:1").also(refuse(2, "nzbs")).also(func(f *seasonFacts) { f.leads = []seasonLead{{Content: key("nzbs"), Keeps: []int64{1, 2}}} }), "get nzb2 by 2 for 2"},
		{"a version that rests", of().missing(1, 1, "nzb1:3").version(2, 1, 1, "nzb2:1").also(rested("", 5*time.Hour)), "get nzb2 by 101 for 101"},
		{"every version rests", of().missing(1, 1, "nzb1:3").version(2, 1, 1, "nzb2:1").also(rested("", 5*time.Hour)).also(rested("v2", 3*time.Hour)), "wait 3h0m0s for sends"},

		// A torrent that another version holds is an offer among them.
		{"held in another version, and an NZB is better", of().version(2, 1, 1, "h:2 nzb1:3").also(func(f *seasonFacts) { f.held, f.holders = []string{"h"}, map[string][]string{"h": {""}} }), "get nzb1 by 101 for 101"},
		{"and no provider is there", newSeasonCase().version(2, 1, 1, "h:2 nzb1:3").also(func(f *seasonFacts) { f.held, f.holders = []string{"h"}, map[string][]string{"h": {""}} }), "bind 101 to h"},
	} {
		if got := nextStep(tc.c.facts).String(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

func closedUntil(at time.Time) map[string]core.KeepIndexer {
	return map[string]core.KeepIndexer{"news": {Until: at}}
}

// An episode with a release that waits is not searched for, whatever it waits for, though a
// search would be due. One that was tried in vain is, and so is one whose release is of an old
// list.
func TestKnownReleaseIsNotSearchedFor(t *testing.T) {
	const day = 24 * time.Hour
	later := func(d time.Duration) int64 { return ms(testEpoch.Add(d)) }
	key := nzbKey + "news:nzb1"
	for _, tc := range []struct {
		name   string
		list   string
		change func(*seasonFacts)
		sent   seasonSend
		want   string
	}{
		{"nothing is known", "", nil, seasonSend{}, "search"},
		{"the indexer's day", "nzb1:1", func(f *seasonFacts) { f.indexers = closedUntil(testEpoch.Add(day)) }, seasonSend{}, "wait 24h0m0s for indexer"},
		{"an account that cannot be read", "nzb1:1", func(f *seasonFacts) { f.unread = testEpoch.Add(time.Hour) }, seasonSend{}, "wait 1h0m0s for account"},
		{"room", "a:1", func(f *seasonFacts) { f.paused = testEpoch.Add(day) }, seasonSend{}, "wait 24h0m0s for account"},
		{"room, after a no of the other one", "a:1", nil, seasonSend{Content: "a", Until: later(day), Account: true, Waits: true}, "wait 24h0m0s for account"},
		{"a provider that does not answer", "nzb1:1", nil, seasonSend{Content: key, Until: later(time.Hour), Waits: true, Rounds: 2}, "wait 1h0m0s for due"},
		{"both kinds of places", "nzb1:1", func(f *seasonFacts) { f.busy = kinds{true, true} }, seasonSend{}, "in line {false true}"},
		{"a pause and the indexer's day after it", "nzb1:1", func(f *seasonFacts) { f.indexers = closedUntil(testEpoch.Add(day)) }, seasonSend{Content: key, Until: later(time.Hour), Waits: true}, "wait 24h0m0s for indexer"},

		{"what the indexer said to a job", "nzb1:1", func(f *seasonFacts) { f.heard = map[string]time.Time{"news": testEpoch.Add(day)} }, seasonSend{}, "wait 24h0m0s for indexer"},
		{"an indexer that somebody else waits for", "nzb1:1", func(f *seasonFacts) {
			f.indexers = map[string]core.KeepIndexer{"news": {}, "other": {Until: testEpoch.Add(day)}}
		}, seasonSend{}, "get nzb1 by 1 for 1"},
		{"a saved one needs no indexer", "nzb1:1", func(f *seasonFacts) { f.indexers = closedUntil(testEpoch.Add(day)) }, seasonSend{Content: key, Saved: true}, "get nzb1 by 1 for 1"},
		{"nor its limits", "nzb1:1", func(f *seasonFacts) { f.indexers = map[string]core.KeepIndexer{"news": {Never: true}} }, seasonSend{Content: key, Saved: true}, "get nzb1 by 1 for 1"},

		{"limits that leave Keep nothing", "nzb1:1", func(f *seasonFacts) { f.indexers = map[string]core.KeepIndexer{"news": {Never: true}} }, seasonSend{}, "search"},
		{"an indexer that is off or gone", "nzb1:1", func(f *seasonFacts) { f.indexers = map[string]core.KeepIndexer{} }, seasonSend{}, "search"},
		{"also of a saved one", "nzb1:1", func(f *seasonFacts) { f.indexers = map[string]core.KeepIndexer{} }, seasonSend{Content: key, Saved: true}, "search"},
		{"asked three times, and nobody knows", "nzb1:1", nil, seasonSend{Content: key, Until: later(day), Waits: true, Rounds: silentRounds}, "search"},
		{"and its indexer waits", "nzb1:1", func(f *seasonFacts) { f.indexers = closedUntil(testEpoch.Add(day)) }, seasonSend{Content: key, Waits: true, Rounds: silentRounds}, "search"},
		{"it failed on the accounts", "a:1", nil, seasonSend{Content: "a", Until: later(day), Account: true}, "search"},
		{"nobody can tell what became of it", "a:1", nil, seasonSend{Content: "a", Until: later(day)}, "search"},
		{"the indexer never gives it out", "nzb1:1", nil, seasonSend{Content: key, Until: later(day)}, "search"},
		{"refused", "nzb1:1", nil, seasonSend{Content: key, Refused: true}, "search"},
	} {
		for _, old := range []bool{false, true} { // the list
			c := newSeasonCase().missing(1, 1, tc.list).searched(1, 4*day).sent(tc.sent).each(func(e *missingEpisode) {
				for i := range e.offers {
					e.offers[i].old = old
				}
			})
			if c.facts.nzbs = true; tc.change != nil {
				tc.change(&c.facts)
			}
			want := tc.want
			if old && strings.HasPrefix(want, "wait") {
				want = "search"
			}
			if got := nextStep(c.facts).String(); got != want {
				t.Errorf("%s, old %t: %s, want %s", tc.name, old, got, want)
			}
			// With no search to come it waits all the same.
			if c.searched(3, time.Hour); strings.HasPrefix(tc.want, "wait") {
				if got := nextStep(c.facts).String(); got != tc.want {
					t.Errorf("%s, old %t, searched just now: %s, want %s", tc.name, old, got, tc.want)
				}
			}
		}
	}
	// What is over by now can be tried again by a new list, but not by an old one.
	for _, tc := range []struct {
		sent     seasonSend
		new, old string
	}{
		{seasonSend{Content: key, Keeps: []int64{1}, Episodes: []core.RatingKey{1}, KeepsUntil: later(-day)}, "get nzb1 by 1 for 1", "search"},
		{seasonSend{Content: key, Until: later(-day)}, "get nzb1 by 1 for 1", "search"},
		{seasonSend{Content: key, Until: later(-day), Waits: true}, "get nzb1 by 1 for 1", "get nzb1 by 1 for 1"},
		{seasonSend{Content: key, Until: later(-day), Waits: true, Rounds: silentRounds - 1}, "get nzb1 by 1 for 1", "get nzb1 by 1 for 1"},
		{seasonSend{Content: key, Until: later(-day), Waits: true, Rounds: silentRounds}, "get nzb1 by 1 for 1", "search"},
		{seasonSend{Content: key, Saved: true}, "get nzb1 by 1 for 1", "get nzb1 by 1 for 1"},
	} {
		for old, want := range map[bool]string{false: tc.new, true: tc.old} {
			c := newSeasonCase().missing(1, 1, "nzb1:1").searched(1, 4*day).sent(tc.sent)
			c.facts.nzbs, c.facts.missing[0].offers[0].old = true, old
			if got := nextStep(c.facts).String(); got != want {
				t.Errorf("%+v, old %t: %s, want %s", tc.sent, old, got, want)
			}
		}
	}
}

// Torrents and NZBs have places of their own, and a season without one for the one gets the
// other. What an episode wants is what is best for it.
func TestPlacesOfBothKinds(t *testing.T) {
	both := func() *seasonCase {
		return newSeasonCase().missing(1, 3, "nzb#:1").missing(4, 6, "p:1*").also(func(f *seasonFacts) { f.nzbs = true })
	}
	better := func() *seasonCase {
		return newSeasonCase().missing(1, 1, "nzb1:3 a:2").also(func(f *seasonFacts) { f.nzbs = true })
	}
	for _, tc := range []struct {
		name string
		c    *seasonCase
		busy kinds
		want string
	}{
		{"both free", both(), kinds{}, "get p by 4 for 4-6"},
		{"no place for NZBs", both(), kinds{nzbs: true}, "get p by 4 for 4-6"},
		{"no place for torrents", both(), kinds{torrents: true}, "get nzb1 by 1 for 1"},
		{"none", both(), kinds{true, true}, "in line {true true}"},
		{"a better NZB waits for its place", better(), kinds{nzbs: true}, "in line {false true}"},
		{"and not for that of torrents", better(), kinds{torrents: true}, "get nzb1 by 1 for 1"},
		{"torrents alone", newSeasonCase().missing(1, 3, "p:1*"), kinds{true, true}, "in line {true false}"},
		{"the other kind has its time", both().also(func(f *seasonFacts) { f.indexers = closedUntil(testEpoch.Add(time.Hour)) }), kinds{torrents: true}, "in line {true false} 1h0m0s"},
	} {
		tc.c.facts.busy = tc.busy
		if got := nextStep(tc.c.facts).String(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// Each state says what can help it, so that no wake forgets one.
func TestWhatHelpsEverySeason(t *testing.T) {
	if len(helpedBy)+1 != len(seasonStands) { // "" is looked at anyway
		t.Errorf("%d states, %d with a word for the calendar", len(helpedBy), len(seasonStands))
	}
	for what, want := range map[help]string{
		anAccount: `waits IN ('account','adds-off','indexer')`,
		anIndexer: `waits IN ('account','due','held','indexer','search','source')`,
		aKind:     `waits IN ('account','adds-off','due','held','indexer','release','source')`,
	} {
		if got := waitsFor(what); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

// What feeds bring joins the list of the search by what its indexer calls it, and one that
// could not be asked for later is none.
func TestFedJoinsNZBs(t *testing.T) {
	fed := func(source, guid, link string) core.Release {
		return core.Release{ID: guid, IndexerID: source, Name: "Signal.S01E01.1080p.WEB.H264-GRP", Protocol: core.ProtocolUsenet, GUID: guid, NZBURL: link, Private: guid == "b"}
	}
	stored := newSeasonCase().missing(1, 1, "nzba:2 x:1").facts.missing[0].offers
	f := seasonFacts{missing: []missingEpisode{{offers: stored}}}
	f.join([]int{0}, []core.KeepSeasonReview{{KeepReview: core.KeepReview{Steps: []int{3, 2, 2, 2, 1}, Eligible: []core.Release{
		fed("news", "b", "https://news.invalid/b"), fed("news", "nzba", "https://news.invalid/a"), fed("other", "nzba", "https://other.invalid/a"), fed("news", "c", ""), fed("news", "b", "https://news.invalid/b"),
	}}}})
	var got []string
	for _, o := range f.missing[0].offers {
		got = append(got, fmt.Sprint(o.key(), " ", o.step, " ", o.pick.Link, " ", o.pick.Private))
	}
	if want := "[nzb:news:b 3 https://news.invalid/b true nzb:news:nzba 2  false nzb:other:nzba 2 https://other.invalid/a false x 1  false]"; fmt.Sprint(got) != want {
		t.Errorf("%v, want %v", got, want)
	}
}

// Whoever takes torrents alone from the feeds is offered no NZB.
func TestFedNZBsForSeasonsAlone(t *testing.T) {
	w := newFeedShelf(lanternShow(), "Paper.Lanterns.S01E01.1080p.WEB-DL-GRP", "Paper.Lanterns.S01E01.1080p.WEB-DL-NZB")
	w.rows[1].Protocol = core.ProtocolUsenet
	w.Later = func(r core.Release) (core.Release, bool) { return r, true }
	got, err := w.FedReleases(t.Context(), askFor(core.EpisodeKey(1, 1, 1)), feedNow, func() bool { return false })
	if err != nil || len(got) != 1 || len(got[0].Eligible) != 1 {
		t.Errorf("%+v, %v", got, err)
	}
	if rows, err := w.find(t.Context(), core.ShowKey(1), feedNow, func() bool { return false }); err != nil || len(rows.nzbs) != 1 {
		t.Errorf("%+v, %v", rows, err)
	}
}

// What the season keeps of each NZB that a lead's job had, whatever became of the job.
func TestSettleNZBLeads(t *testing.T) {
	now := testEpoch.Add(time.Hour)
	week, morning := ms(now.Add(nothingFor)), now.Add(9*time.Hour)
	nzb := func(id string) Pick {
		target, _ := json.Marshal(core.ReleaseTarget{PackID: id})
		return Pick{Version: 1, Protocol: UsenetProtocol, Source: "news", Release: id + "@1", Target: string(target), GUID: id, Link: "https://news.invalid/" + id}
	}
	saved := seasonSend{Saved: true}
	absent := seasonSend{Keeps: []int64{1}, Episodes: []core.RatingKey{9}, KeepsUntil: week}
	unfit := seasonSend{Unfit: map[string][]int64{"v2": {1}}, KeepsUntil: week}
	for _, tc := range []struct {
		name   string
		said   string  // of a and b
		also   int64   // until when
		of     Attempt // whose word a held note is
		heard  bool
		end    SeasonEnd
		until  time.Time
		done   bool
		sends  map[string]seasonSend
		miss   int
		before int       // rounds that said nothing of either
		since  time.Time // of the last edit
	}{
		{name: "the first is good", done: true, said: "matched ", sends: map[string]seasonSend{"a": saved}},
		{name: "the second is good after rounds in vain", before: 5, done: true, said: NZBRefused + " matched", sends: map[string]seasonSend{"a": {Refused: true, Rounds: 5}, "b": saved}},
		{name: "a round that is over by now", end: EndAccount, until: morning, said: attemptHeld + " ", also: ms(now.Add(-time.Minute)), of: Attempt{Account: UsenetProvider}, before: 1,
			sends: map[string]seasonSend{"a": {Until: ms(morning), Waits: true, Rounds: 2}, "b": {Until: ms(morning), Waits: true, Rounds: 1}}},
		{name: "the second is good", done: true, said: NZBRefused + " matched", sends: map[string]seasonSend{"a": {Refused: true}, "b": saved}},
		{name: "nobody can prove the first", done: true, said: NZBUnproven + " matched", sends: map[string]seasonSend{"a": {Saved: true, Unproven: []core.RatingKey{9}}, "b": saved}},
		{name: "nobody can prove either", before: 2, end: EndEpisode, said: NZBUnproven + " " + NZBUnproven, miss: 1,
			sends: map[string]seasonSend{"a": {Saved: true, Unproven: []core.RatingKey{9}}, "b": {Saved: true, Unproven: []core.RatingKey{9}}}},
		{name: "the pack lacks it, and the second is good", done: true, said: NZBWrongFile + " matched", sends: map[string]seasonSend{"a": absent, "b": saved}},
		{name: "articles of its file are gone", end: EndEpisode, said: NZBIncomplete + " " + NZBUnclear, sends: map[string]seasonSend{"a": absent, "b": {Refused: true}}, miss: 1},
		{name: "no media, and one that does not fit", end: EndEpisode, said: NZBNotMedia + " " + AttemptUnfit, sends: map[string]seasonSend{"a": {Refused: true}, "b": unfit}, miss: 1},
		{name: "none fits any more", end: EndEpisode, said: " ", sends: map[string]seasonSend{"a": unfit, "b": unfit}, miss: 1},
		{name: "the indexer never hands them out", end: EndEpisode, said: "refused refused", sends: map[string]seasonSend{"a": {Until: week}, "b": {Until: week}}, miss: 1},
		{name: "the day is over", end: EndAccount, until: morning, said: attemptHeld + " " + attemptHeld, also: ms(morning), of: Attempt{Indexer: "news"}, heard: true},
		{name: "one is no good, and the day is over", end: EndAccount, until: morning, said: NZBRefused + " " + attemptHeld, also: ms(morning), of: Attempt{Indexer: "news"}, heard: true,
			sends: map[string]seasonSend{"a": {Refused: true}}, miss: 1},
		{name: "one may be asked for again tomorrow", end: EndAccount, until: morning, said: NZBRefused + " " + attemptHeld, also: ms(morning),
			sends: map[string]seasonSend{"a": {Refused: true}, "b": {Until: ms(morning), Waits: true}}, miss: 1},
		{name: "one is new and lacks an article", end: EndAccount, until: morning, said: attemptHeld + " ", also: ms(morning), of: Attempt{Saved: true},
			sends: map[string]seasonSend{"a": {Until: ms(morning), Waits: true, Saved: true}}},
		{name: "the providers say nothing", end: EndAccount, until: now.Add(NZBAgain), said: attemptHeld + " " + attemptHeld, also: ms(now.Add(NZBAgain)), of: Attempt{Account: UsenetProvider},
			sends: map[string]seasonSend{"a": {Until: ms(now.Add(NZBAgain)), Waits: true, Rounds: 1}, "b": {Until: ms(now.Add(NZBAgain)), Waits: true, Rounds: 1}}},
		{name: "it waited too long for a play", before: 2, end: EndAccount, until: morning, said: " ", sends: map[string]seasonSend{"a": {Until: ms(morning), Waits: true, Rounds: 2}, "b": {Until: ms(morning), Waits: true, Rounds: 2}}},
		{name: "one is no good, and then somebody played", end: EndAccount, until: morning, said: NZBRefused + " ", sends: map[string]seasonSend{"a": {Refused: true}, "b": {Until: ms(morning), Waits: true}}, miss: 1},
		{name: "the day was over before somebody edited the limits", since: now, end: EndAccount, until: morning, said: attemptHeld + " " + attemptHeld, also: ms(morning), of: Attempt{Indexer: "news"}},
		{name: "not its time", end: EndNothing, said: " ", miss: 1},
		{name: "blocked for good", end: EndNothing, said: NZBRefused + " ", sends: map[string]seasonSend{"a": {Refused: true}}, miss: 1},
	} {
		p := nzb("a")
		p.More = []Pick{nzb("b")}
		j := Job{ID: 7, KeepID: 1, TitleKey: 9, Kind: JobSeason, Status: JobDone, ResumeRelease: p.Encode(), CreatedAt: testEpoch}
		var first, second string
		for i, c := range tc.said {
			if c == ' ' {
				first, second = tc.said[:i], tc.said[i+1:]
			}
		}
		for id, outcome := range map[string]string{"a": first, "b": second} {
			if outcome != "" {
				a := Attempt{ReleaseID: id + "@1", Outcome: outcome}
				if outcome == attemptHeld {
					a.Until, a.Account, a.Indexer, a.Saved = tc.also, tc.of.Account, tc.of.Indexer, tc.of.Saved
				}
				j.Attempts = append(j.Attempts, a)
			}
		}
		if !tc.done {
			j.EndSeason(tc.end, tc.until)
		}
		st := seasonState{counts: []leadCount{{Version: "v2", Misses: 4}}, since: tc.since, leads: []seasonLead{{Job: 7, Content: p.offerKey(), Version: "v2"}}}
		if tc.before > 0 {
			st.sends = []seasonSend{{Content: nzb("a").offerKey(), Rounds: tc.before}, {Content: nzb("b").offerKey(), Rounds: tc.before}}
		}
		st.settle(map[int64]*Job{7: &j}, now)
		if tc.miss += 4; tc.done {
			tc.miss = 0
		}
		got := map[string]string{}
		for _, s := range st.sends {
			got[s.Content] = fmt.Sprintf("%+v", s)
		}
		want := map[string]string{}
		for id, s := range tc.sends {
			s.Content = nzb(id).offerKey()
			want[s.Content] = fmt.Sprintf("%+v", s)
		}
		if until := st.heard["news"]; until.Equal(morning) != tc.heard {
			t.Errorf("%s: the indexer gives out nothing until %s", tc.name, until)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) || countOf(st.counts, "v2").Misses != tc.miss || len(st.counts) != 1 || len(st.leads) != 0 {
			t.Errorf("%s: %+v, %v; want %d, %v", tc.name, st.counts, got, tc.miss, want)
		}
	}
	// That it is saved counts until a job had to ask for it, or could not use it.
	for _, tc := range []struct {
		said Attempt
		is   bool
	}{
		{Attempt{Outcome: "matched"}, true},
		{Attempt{Outcome: NZBWrongFile}, true},
		{Attempt{Outcome: NZBIncomplete}, true},
		{Attempt{Outcome: AttemptUnfit}, true},
		{Attempt{Outcome: attemptHeld, Until: ms(morning), Account: UsenetProvider}, true},
		{Attempt{Outcome: attemptHeld, Until: ms(morning), Indexer: "news"}, false},
		{Attempt{Outcome: attemptHeld, Until: ms(now), Indexer: "news"}, false},
		{Attempt{Outcome: "refused"}, false},
		{Attempt{Outcome: NZBUnclear}, false},
		{Attempt{Outcome: NZBNotMedia}, false},
	} {
		p := nzb("a")
		tc.said.ReleaseID = p.Release
		j := Job{ID: 7, KeepID: 1, TitleKey: 9, Kind: JobSeason, Status: JobDone, ResumeRelease: p.Encode(), Attempts: []Attempt{tc.said}}
		st := seasonState{sends: []seasonSend{{Content: p.offerKey(), Saved: true}}, leads: []seasonLead{{Job: 7, Content: p.offerKey()}}}
		st.settle(map[int64]*Job{7: &j}, now)
		if is := slices.ContainsFunc(st.sends, func(t seasonSend) bool { return t.Saved }); is != tc.is {
			t.Errorf("after %+v: saved %t", tc.said, is)
		}
	}
	// A job that is gone says nothing of them: what was downloaded is written down for itself.
	st := seasonState{leads: []seasonLead{{Job: 7, Content: nzb("a").offerKey()}}}
	if st.settle(map[int64]*Job{7: nil}, now); len(st.sends) != 0 || len(st.leads) != 0 {
		t.Errorf("gone: %+v", st)
	}
}

// An NZB of which the providers say nothing is tried at longer and longer intervals, though
// each lead begins anew, and a day apart at most.
func TestRoundsOfAnNZB(t *testing.T) {
	now, st := testEpoch, seasonState{}
	var waits []time.Duration
	for range 9 {
		st.send("nzb:news:a").round(now.Add(NZBAgain), now)
		until := fromMS(st.sends[0].Until)
		waits, now = append(waits, until.Sub(now)), until
		if st.settle(nil, now); len(st.sends) != 1 {
			t.Fatal("forgotten")
		}
	}
	if want := "[30m0s 1h0m0s 2h0m0s 4h0m0s 8h0m0s 16h0m0s 24h0m0s 24h0m0s 24h0m0s]"; fmt.Sprint(waits) != want {
		t.Errorf("%v, want %s", waits, want)
	}
	if st.forget(map[string]bool{"nzb:news:a": true}, now.Add(nothingFor)); len(st.sends) != 1 {
		t.Error("it is forgotten, though the list has it")
	}
	if st.forget(nil, now.Add(nothingFor)); len(st.sends) != 0 {
		t.Error("a week later it is still known")
	}
}

// The places for NZBs and those for torrents take nothing from each other, and of each a
// person's show finds one free.
func TestLeadPlaces(t *testing.T) {
	for _, tc := range []struct {
		taken                         leadPlaces
		torrent, listed, nzb, listNZB bool
	}{
		{leadPlaces{}, true, true, true, true},
		{leadPlaces{torrents: seasonLeads, listTorrents: 1}, false, false, true, true},
		{leadPlaces{torrents: seasonListLeads, listTorrents: seasonListLeads}, true, false, true, true},
		{leadPlaces{nzbs: nzbLeads}, true, true, false, false},
		{leadPlaces{nzbs: 1, listNZBs: 1}, true, true, true, false},
		{leadPlaces{nzbs: 1}, true, true, true, true},
	} {
		if p := tc.taken; p.free(false, false) != tc.torrent || p.free(false, true) != tc.listed || p.free(true, false) != tc.nzb || p.free(true, true) != tc.listNZB {
			t.Errorf("%+v", p)
		}
	}
}

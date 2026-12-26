package keep

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A season's facts are written short in these tests. Episodes are their keeps, 1
// and on. A list is "pack:2* web:1", best first: the release, its quality step,
// and a star for a pack, an exclamation mark for one that is on an account. One whose name
// begins with nzb is an NZB.
type seasonCase struct {
	facts seasonFacts
}

func (c *seasonCase) missing(from, to int, list string) *seasonCase {
	for n := from; n <= to; n++ {
		e := missingEpisode{Vacancy: Vacancy{KeepID: int64(n), TitleKey: core.RatingKey(n)}, number: n, wait: SeasonWait{Out: testEpoch.AddDate(-1, 0, 0), Kept: testEpoch.AddDate(0, 0, -30)}}
		for _, o := range strings.Fields(strings.ReplaceAll(list, "#", fmt.Sprint(n))) {
			var r seasonOffered
			name, step, _ := strings.Cut(o, ":")
			r.pack, r.onAccount = strings.Contains(step, "*"), strings.Contains(step, "!")
			fmt.Sscan(strings.Trim(step, "*!"), &r.step)
			r.pick = Pick{Content: name, Release: fmt.Sprint(name, "/", n)}
			if strings.HasPrefix(name, "nzb") {
				r.pick = Pick{Protocol: UsenetProtocol, Source: "news", GUID: name, Release: fmt.Sprint(nzbKey, "news:", name, "/", n)}
			}
			e.offers = append(e.offers, r)
		}
		c.facts.missing = append(c.facts.missing, e)
	}
	return c
}

// version adds what the same episodes miss in a further version: their keeps are 100 and
// on in the second, 200 and on in the third.
func (c *seasonCase) version(v, from, to int, list string) *seasonCase {
	had := len(c.facts.missing)
	c.missing(from, to, list)
	for i := had; i < len(c.facts.missing); i++ {
		e := &c.facts.missing[i]
		e.KeepID, e.Version = e.KeepID+int64(100*(v-1)), fmt.Sprint("v", v)
		for k := range e.offers {
			e.offers[k].pick.Release = fmt.Sprint(e.offers[k].key(), "/", e.KeepID)
		}
	}
	// As they are read: the versions of an episode follow each other.
	slices.SortStableFunc(c.facts.missing, func(a, b missingEpisode) int { return a.number - b.number })
	return c
}

func (c *seasonCase) also(change func(*seasonFacts)) *seasonCase {
	change(&c.facts)
	return c
}

// each changes every missing episode.
func (c *seasonCase) each(change func(*missingEpisode)) *seasonCase {
	for i := range c.facts.missing {
		change(&c.facts.missing[i])
	}
	return c
}

func (c *seasonCase) sent(t ...seasonSend) *seasonCase {
	c.facts.sends = append(c.facts.sends, t...)
	return c
}

func (c *seasonCase) read(t ...seasonRead) *seasonCase {
	c.facts.reads = append(c.facts.reads, t...)
	return c
}

func (c *seasonCase) searched(times int, ago time.Duration) *seasonCase {
	return c.each(func(e *missingEpisode) { e.wait.Searches, e.wait.Searched = times, testEpoch.Add(-ago) })
}

// misses has so many leads of a version bring nothing, and rested has it rest.
func misses(version string, n int) func(*seasonFacts) {
	return func(f *seasonFacts) { f.counts = append(f.counts, leadCount{Version: version, Misses: n}) }
}

func rested(version string, d time.Duration) func(*seasonFacts) {
	return func(f *seasonFacts) {
		f.counts = append(f.counts, leadCount{Version: version, Misses: FirstTries, RestsUntil: ms(f.now.Add(d))})
	}
}

func newSeasonCase() *seasonCase {
	return &seasonCase{seasonFacts{now: testEpoch, adds: true, tries: FirstTries}}
}

func (m seasonMove) String() string {
	span := func(ids []int64) string {
		if len(ids) == 0 {
			return "-"
		}
		if n := len(ids); n > 1 && ids[n-1]-ids[0] == int64(n-1) {
			return fmt.Sprint(ids[0], "-", ids[n-1])
		}
		return strings.Trim(strings.ReplaceAll(fmt.Sprint(ids), " ", ","), "[]")
	}
	switch m.do {
	case stepBind:
		return fmt.Sprintf("bind %s to %s", span(m.keeps), m.content)
	case stepLead:
		if m.pick.offerKey() != m.content || m.pick.Release != fmt.Sprint(m.content, "/", m.episode.KeepID) {
			return "a lead with another's release"
		}
		more := ""
		for _, p := range m.pick.More {
			more += " or " + p.GUID
		}
		if m.line.any() {
			at := ""
			if !m.at.IsZero() {
				at = fmt.Sprint(" ", m.at.Sub(testEpoch))
			}
			return fmt.Sprintf("in line %v%s", m.line, at)
		}
		return fmt.Sprintf("get %s%s by %d for %s", strings.TrimPrefix(m.content, nzbKey+"news:"), more, m.episode.KeepID, span(m.keeps))
	case stepSearch:
		return "search"
	}
	if m.at.IsZero() {
		return strings.TrimSpace("rest " + m.waits)
	}
	return fmt.Sprintf("wait %s for %s", m.at.Sub(testEpoch), m.waits)
}

// What comes next for a season, by what a look found.
func TestNextStep(t *testing.T) {
	const day = 24 * time.Hour
	in := func(d time.Duration) int64 { return ms(testEpoch.Add(d)) }
	lead := func(content string, keeps ...int64) func(*seasonFacts) {
		return func(f *seasonFacts) {
			f.leads = append(f.leads, seasonLead{Job: 1, Content: content, Keeps: keeps})
		}
	}
	holds := func(contents ...string) func(*seasonFacts) {
		return func(f *seasonFacts) { f.held = contents }
	}
	for _, tc := range []struct {
		name string
		c    *seasonCase
		want string
	}{
		{"nothing missing", newSeasonCase(), "rest"},

		// What is held.
		{"a held pack", newSeasonCase().missing(1, 24, "").also(holds("h")), "bind 1-24 to h"},
		{"a held pack before a better one", newSeasonCase().missing(1, 24, "p:9*").also(holds("h")), "bind 1-24 to h"},
		{"a held pack and no adds", newSeasonCase().missing(1, 24, "p:9*").also(holds("h")).also(func(f *seasonFacts) { f.adds = false }), "bind 1-24 to h"},
		{"a page at a time", newSeasonCase().missing(1, 100, "").also(holds("h")), "bind 1-64 to h"},
		{"the rest of them", newSeasonCase().missing(65, 100, "").also(holds("h")), "bind 65-100 to h"},
		{"not in the first", newSeasonCase().missing(1, 3, "").also(holds("h", "k")).read(seasonRead{Content: "h", Keeps: []int64{1, 2, 3}, Until: in(day)}), "bind 1-3 to k"},
		{"not for some", newSeasonCase().missing(1, 3, "").also(holds("h")).read(seasonRead{Content: "h", Keeps: []int64{1, 3}, Until: in(day)}), "bind 2 to h"},
		{"for nobody", newSeasonCase().missing(1, 3, "p:1*").also(holds("h")).read(seasonRead{Content: "h", Useless: true, Until: in(day)}), "get p by 1 for 1-3"},
		{"a week later", newSeasonCase().missing(1, 3, "").also(holds("h")).read(seasonRead{Content: "h", Useless: true, Keeps: []int64{1, 2, 3}, Until: in(0)}), "bind 1-3 to h"},
		{"refused somewhere, and held now", newSeasonCase().missing(2, 24, "p:3*").also(holds("h")).sent(seasonSend{Content: "h", Refused: true}), "bind 2-24 to h"},
		{"nothing for three leads, and held now", newSeasonCase().missing(1, 24, "").also(holds("h")).sent(seasonSend{Content: "h", Keeps: []int64{1, 2, 3}, KeepsUntil: in(day)}), "bind 1-24 to h"},
		{"unreadable for now", newSeasonCase().missing(1, 3, "p:2*").also(holds("h")).read(seasonRead{Content: "h", Unsure: []int64{1, 2, 3}, Unclear: 1, Again: in(10 * time.Minute), Until: in(day)}), "wait 10m0s for held"},
		{"unreadable, but not for one", newSeasonCase().missing(1, 3, "p:2*").also(holds("h")).read(seasonRead{Content: "h", Keeps: []int64{2}, Unsure: []int64{1, 3}, Unclear: 1, Again: in(10 * time.Minute), Until: in(day)}), "get p by 2 for 2"},
		{"unreadable, and in the list", newSeasonCase().missing(1, 3, "p:2* h:1*").also(holds("h")).read(seasonRead{Content: "h", Unsure: []int64{1, 2, 3}, Unclear: 1, Again: in(10 * time.Minute), Until: in(day)}), "get h by 1 for 1-3"},
		{"unreadable for one, and one was not asked for", newSeasonCase().missing(1, 65, "").also(holds("h")).read(seasonRead{Content: "h", Keeps: []int64{1, 2, 3}, Unsure: []int64{4}, Unclear: 1, Again: in(10 * time.Minute), Until: in(day)}), "bind 5-65 to h"},
		{"to be read again", newSeasonCase().missing(1, 3, "p:2*").also(holds("h")).read(seasonRead{Content: "h", Keeps: []int64{1}, Unsure: []int64{2, 3}, Unclear: 1, Again: in(0), Until: in(day)}), "bind 2-3 to h"},
		{"unreadable too often", newSeasonCase().missing(1, 3, "p:2*").also(holds("h")).read(seasonRead{Content: "h", Unsure: []int64{1, 2, 3}, Unclear: 4, Again: in(nothingFor), Until: in(day)}), "get p by 1 for 1-3"},
		{"read, and in the list", newSeasonCase().missing(1, 3, "h:3* p:2*").also(holds("h")).read(seasonRead{Content: "h", Keeps: []int64{1, 2, 3}, Until: in(day)}), "get p by 1 for 1-3"},

		// Which release.
		{"a pack for all", newSeasonCase().missing(1, 24, "p:2* e#:2"), "get p by 1 for 1-24"},
		{"a pack ranked below the singles", newSeasonCase().missing(1, 24, "e#:2 p:2*"), "get p by 1 for 1-24"},
		{"a pack of lower quality", newSeasonCase().missing(1, 24, "e#:2 p:1*"), "get e1 by 1 for 1"},
		{"one single is better than the pack", newSeasonCase().missing(1, 1, "e1:3 p:2*").missing(2, 24, "e#:2 p:2*"), "get p by 2 for 1-24"},
		{"all but one single are better", newSeasonCase().missing(1, 23, "e#:3 p:2*").missing(24, 24, "e24:2 p:2*"), "get e1 by 1 for 1"},
		{"and the first is the odd one", newSeasonCase().missing(1, 1, "p:2* e1:2").missing(2, 24, "e#:3 p:2*"), "get e1 by 1 for 1"},
		{"and it is only in the pack", newSeasonCase().missing(1, 1, "p:2*").missing(2, 24, "e#:3 p:2*"), "get e2 by 2 for 2"},
		{"or as a worse single", newSeasonCase().missing(1, 1, "p:2* e1:1").missing(2, 24, "e#:3 p:2*"), "get e2 by 2 for 2"},
		{"all but two are better", newSeasonCase().missing(1, 22, "e#:3 p:2*").missing(23, 24, "p:2*"), "get e1 by 1 for 1"},
		{"and the first are the odd ones", newSeasonCase().missing(1, 2, "p:2*").missing(3, 24, "e#:3 p:2*"), "get e3 by 3 for 3"},
		{"half are better", newSeasonCase().missing(1, 2, "e#:3 p:2*").missing(3, 4, "p:2*"), "get p by 3 for 1-4"},
		{"the odd ones are left", newSeasonCase().missing(23, 24, "p:2*"), "get p by 23 for 23-24"},
		{"the pack for more", newSeasonCase().missing(1, 6, "a:2* b:2*").missing(7, 9, "b:2*"), "get b by 1 for 1-9"},
		{"the better pack for fewer", newSeasonCase().missing(1, 6, "a:3* b:2*").missing(7, 24, "b:2*"), "get a by 1 for 1-6"},
		{"the better rank", newSeasonCase().missing(1, 9, "b:2* a:2*"), "get b by 1 for 1-9"},
		{"a pack with one that is missing", newSeasonCase().missing(5, 5, "e5:2 p:2*"), "get e5 by 5 for 5"},
		{"only a pack", newSeasonCase().missing(5, 5, "p:1*"), "get p by 5 for 5"},
		{"a pack on an account", newSeasonCase().missing(1, 9, "p:3* e#:3 there:3*!"), "get there by 1 for 1-9"},
		{"on an account, and most have better", newSeasonCase().missing(1, 2, "there:1*!").missing(3, 9, "e#:3 there:1*!"), "get e3 by 3 for 3"},
		{"on an account, and most have not", newSeasonCase().missing(1, 2, "e#:3 there:1*!").missing(3, 9, "there:1*!"), "get there by 3 for 1-9"},
		{"on an account, and nothing better listed", newSeasonCase().missing(1, 1, "there:1*!"), "get there by 1 for 1"},
		{"on an account, and one of two has better", newSeasonCase().missing(1, 1, "e1:3 there:2*!").missing(2, 2, "there:2*!"), "get e1 by 1 for 1"},
		{"on an account, of lower quality for more", newSeasonCase().missing(1, 2, "low:1*! high:3*!").missing(3, 6, "low:1*!"), "get high by 1 for 1-2"},
		{"on an account, of lower quality than another pack", newSeasonCase().missing(1, 4, "low:1*!").missing(5, 6, "p:3*"), "get low by 1 for 1-4"},
		{"one torrent from two sources", newSeasonCase().missing(1, 2, "a:1* a:2*"), "get a by 1 for 1-2"},
		{"and a single between them", newSeasonCase().missing(1, 2, "a:1* e#:2 a:3*"), "get a by 1 for 1-2"},
		{"a better pack that only one is in", newSeasonCase().missing(1, 1, "p:1*").missing(2, 2, "q:3* s:2 p:1*"), "get q by 2 for 2"},
		{"a single on an account", newSeasonCase().missing(1, 2, "e#:3 there#:1!"), "get e1 by 1 for 1"},
		{"none of the first has any", newSeasonCase().missing(1, 2, "").missing(3, 4, "e#:1").searched(1, time.Hour), "get e3 by 3 for 3"},

		// What was tried.
		{"the next pack", newSeasonCase().missing(1, 9, "p:3* q:3*").sent(seasonSend{Content: "p", Refused: true}), "get q by 1 for 1-9"},
		{"on no account for now", newSeasonCase().missing(1, 9, "p:3* q:3*").sent(seasonSend{Content: "p", Until: in(day), Account: true}), "get q by 1 for 1-9"},
		{"only that one", newSeasonCase().missing(1, 9, "p:3*").searched(1, time.Hour).sent(seasonSend{Content: "p", Until: in(day), Account: true}), "wait 24h0m0s for account"},
		{"nobody knows what became of it", newSeasonCase().missing(1, 9, "p:3*").searched(3, time.Hour).sent(seasonSend{Content: "p", Until: in(day)}), "wait 24h0m0s for due"},
		{"its time is over", newSeasonCase().missing(1, 9, "p:3*").sent(seasonSend{Content: "p", Until: in(0), Account: true}), "get p by 1 for 1-9"},
		{"no account at all", newSeasonCase().missing(1, 9, "p:3* q:3*").also(func(f *seasonFacts) { f.paused = f.now.Add(day) }), "wait 24h0m0s for account"},
		{"nothing for the first", newSeasonCase().missing(1, 3, "p:3*").sent(seasonSend{Content: "p", Keeps: []int64{1}, KeepsUntil: in(day)}), "get p by 2 for 2-3"},
		{"nothing for three", newSeasonCase().missing(1, 9, "p:3* q:3*").sent(seasonSend{Content: "p", Keeps: []int64{1, 2, 3}, KeepsUntil: in(day)}), "get q by 1 for 1-9"},
		{"nothing for three, and no other", newSeasonCase().missing(1, 9, "p:3*").searched(3, 9*day).sent(seasonSend{Content: "p", Keeps: []int64{1, 2, 3}, KeepsUntil: in(day)}), "rest release"},
		{"nothing for three a week ago", newSeasonCase().missing(1, 9, "p:3* q:3*").sent(seasonSend{Content: "p", Keeps: []int64{1, 2, 3}, KeepsUntil: in(0)}), "get p by 1 for 1-9"},
		{"put off", newSeasonCase().missing(1, 1, "e#:1").each(func(e *missingEpisode) { e.off = testEpoch.Add(time.Hour) }).missing(2, 2, "e#:1"), "get e2 by 2 for 2"},
		{"both put off", newSeasonCase().missing(1, 2, "e#:1").each(func(e *missingEpisode) { e.off = testEpoch.Add(time.Duration(e.number) * time.Hour) }), "wait 1h0m0s for due"},
		{"too many leads in a row", newSeasonCase().missing(1, 9, "p:3*").also(rested("", day)), "wait 24h0m0s for sends"},
		{"too many, and something is held", newSeasonCase().missing(1, 9, "p:3*").also(holds("h")).also(rested("", day)), "bind 1-9 to h"},

		// Leads at work.
		{"a pack on its way", newSeasonCase().missing(2, 24, "p:3* e#:3").also(lead("p", 1)), "rest add"},
		{"a single on its way", newSeasonCase().missing(2, 4, "e#:3").also(lead("e1", 1)), "get e2 by 2 for 2"},
		{"a pack for some on its way", newSeasonCase().missing(2, 6, "").missing(7, 8, "e#:1").also(lead("p", 1, 2, 3, 4, 5, 6)), "get e7 by 7 for 7"},

		// Nothing may be added, or not by the turn.
		{"nine without a copy, and one at work", newSeasonCase().missing(2, 4, "e#:3").also(lead("e1", 1)).also(misses("", 9)), "rest add"},
		{"eight, and one at work", newSeasonCase().missing(2, 4, "e#:3").also(lead("e1", 1)).also(misses("", 8)), "get e2 by 2 for 2"},
		{"nothing to get, beside a lead", newSeasonCase().missing(2, 4, "").also(lead("e1", 1)), "rest add"},
		{"adds are off", newSeasonCase().missing(1, 9, "").also(func(f *seasonFacts) { f.adds = false }), "rest adds-off"},
		{"a person searched", newSeasonCase().missing(1, 9, "p:3*").also(func(f *seasonFacts) { f.person = f.now.Add(9 * time.Minute) }), "wait 9m0s for person"},
		{"a pin", newSeasonCase().missing(1, 1, "e1:1").each(func(e *missingEpisode) { e.pinned = true }), "rest pin"},
		{"a pin on one", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.pinned = true }).missing(2, 2, "e2:1"), "get e2 by 2 for 2"},

		// Searching.
		{"never searched", newSeasonCase().missing(1, 24, ""), "search"},
		{"searched an hour ago", newSeasonCase().missing(1, 24, "").searched(1, time.Hour), "wait 71h0m0s for due"},
		{"three days ago", newSeasonCase().missing(1, 24, "").searched(1, 3*day), "search"},
		{"often enough", newSeasonCase().missing(1, 24, "").searched(3, 9*day), "rest release"},
		{"one new", newSeasonCase().missing(1, 24, "").searched(3, 9*day).missing(25, 25, ""), "search"},
		{"one of yesterday", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.wait.Out = testEpoch.Add(-time.Hour) }), "wait 23h0m0s for due"},
		{"a list first", newSeasonCase().missing(1, 1, "").missing(2, 2, "e2:1"), "get e2 by 2 for 2"},
		{"nobody to ask", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.wait.Unasked = testEpoch.Add(5 * time.Hour) }), "wait 5h0m0s for source"},
		{"no source for it", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.wait.NoSource = true }), "rest source"},
		{"no source at all", newSeasonCase().missing(1, 2, "").each(func(e *missingEpisode) { e.unserved = true }), "rest source"},
		{"no source for one, the other was often enough", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.unserved = true }).missing(2, 2, "").also(func(f *seasonFacts) {
			f.missing[1].wait.Searches, f.missing[1].wait.Searched = 3, testEpoch.Add(-9*day)
		}), "rest source"},
		{"no source for one, the other is due", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.unserved = true }).missing(2, 2, ""), "search"},
		{"seven without an answer after two", newSeasonCase().missing(1, 2, "").searched(2, 9*day).each(func(e *missingEpisode) { e.wait.Tries, e.wait.Tried = 7, testEpoch.Add(-day) }), "rest release"},
		{"one cannot be searched", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.find = findsNot }).missing(2, 9, ""), "search"},
		{"none can", newSeasonCase().missing(1, 2, "").each(func(e *missingEpisode) { e.find = findsNot }), "rest no-search"},
		{"one cannot, the others were often enough", newSeasonCase().missing(2, 9, "").searched(3, 9*day).missing(1, 1, "").also(func(f *seasonFacts) { f.missing[8].find = findsNot }), "rest release"},
		{"one cannot be read", newSeasonCase().missing(1, 1, "").each(func(e *missingEpisode) { e.find = findsLater }).missing(2, 9, ""), "search"},
		{"none can be read", newSeasonCase().missing(1, 2, "").each(func(e *missingEpisode) { e.find = findsLater }), "wait 10m0s for retry"},
		{"all tried", newSeasonCase().missing(1, 1, "p:1*").searched(3, 9*day).sent(seasonSend{Content: "p", Refused: true}), "rest release"},
	} {
		if got := nextStep(tc.c.facts).String(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// A season of a show in several versions: one torrent serves all that take it as their
// best, and what one of them holds is an offer for the others.
func TestNextStepOfVersions(t *testing.T) {
	const day = 24 * time.Hour
	in := func(d time.Duration) int64 { return ms(testEpoch.Add(d)) }
	first := map[string][]string{"h": {""}}
	lead := func(content, version string, keeps ...int64) func(*seasonFacts) {
		return func(f *seasonFacts) {
			f.leads = append(f.leads, seasonLead{Job: 1, Content: content, Version: version, Keeps: keeps})
		}
	}
	holds := func(of map[string][]string) func(*seasonFacts) {
		return func(f *seasonFacts) { f.held, f.holders = []string{"h"}, of }
	}
	for _, tc := range []struct {
		name string
		c    *seasonCase
		want string
	}{
		// Which release.
		{"one episode, three versions", newSeasonCase().missing(1, 1, "a:1").version(2, 1, 1, "a:3").version(3, 1, 1, "a:2"), "get a by 1 for 1,101,201"},
		{"the one that serves both", newSeasonCase().missing(1, 1, "a:2 b:2").version(2, 1, 1, "b:1"), "get b by 1 for 1,101"},
		{"but not for a worse one", newSeasonCase().missing(1, 1, "a:2 b:1").version(2, 1, 1, "b:1"), "get a by 1 for 1"},
		{"nor where the other has a better", newSeasonCase().missing(1, 1, "a:2 b:2").version(2, 1, 1, "c:2 b:1"), "get a by 1 for 1"},
		{"a pack that serves both", newSeasonCase().missing(1, 3, "p:2* q:2*").version(2, 1, 3, "q:1*"), "get q by 1 for 1,2,3,101,102,103"},
		{"a pack for more episodes, not versions", newSeasonCase().missing(1, 2, "p:2* q:2*").missing(3, 3, "p:2*").version(2, 1, 2, "q:1*"), "get p by 1 for 1-3"},
		{"a pack with one that is missing", newSeasonCase().missing(5, 5, "e5:2 p:2*").version(2, 5, 5, "e5:2 p:2*").version(3, 5, 5, "e5:2 p:2*"), "get e5 by 5 for 5,105,205"},
		{"two and a half", newSeasonCase().missing(1, 1, "e1:3 p:2*").version(2, 1, 1, "p:2*").missing(2, 2, "e2:3 p:2*").version(2, 2, 2, "p:2*"), "get p by 101 for 101-102"},

		// What another version holds.
		{"held by the first, and as good", newSeasonCase().version(2, 1, 3, "p:2* h:2*").also(holds(first)), "bind 101-103 to h"},
		{"held by the first, and worse", newSeasonCase().version(2, 1, 3, "p:2* h:1*").also(holds(first)), "get p by 101 for 101-103"},
		{"the better one is refused", newSeasonCase().version(2, 1, 3, "p:2* h:1*").also(holds(first)).sent(seasonSend{Content: "p", Refused: true}), "bind 101-103 to h"},
		{"the better one waits", newSeasonCase().version(2, 1, 3, "p:2* h:1*").also(holds(first)).sent(seasonSend{Content: "p", Until: in(day), Account: true}), "bind 101-103 to h"},
		{"the better one is on its way", newSeasonCase().version(2, 1, 3, "p:2* h:1*").also(holds(first)).also(func(f *seasonFacts) {
			f.leads = []seasonLead{{Job: 1, Content: "p", Version: "v2", Keeps: []int64{101, 102, 103}}}
		}), "rest add"},
		{"held by its own", newSeasonCase().version(2, 1, 3, "p:2* h:1*").also(holds(map[string][]string{"h": {"", "v2"}})), "bind 101-103 to h"},
		{"adds are off", newSeasonCase().version(2, 1, 3, "p:2* h:1*").also(holds(first)).also(func(f *seasonFacts) { f.adds = false }), "bind 101-103 to h"},
		{"not in its list, and nothing else", newSeasonCase().version(2, 1, 3, "").searched(1, time.Hour).also(holds(first)), "bind 101-103 to h"},
		{"not searched for yet", newSeasonCase().version(2, 1, 3, "").also(holds(first)), "search"},
		{"not in its list, and another is", newSeasonCase().version(2, 1, 3, "p:1*").searched(1, time.Hour).also(holds(first)), "get p by 101 for 101-103"},
		{"not in its list, and a source is still missing", newSeasonCase().version(2, 1, 3, "").each(func(e *missingEpisode) { e.wait.Tries, e.wait.Tried = 1, testEpoch.Add(-30*time.Minute) }).also(holds(first)), "wait 30m0s for due"},
		{"not in its list, and it has no source", newSeasonCase().version(2, 1, 3, "").each(func(e *missingEpisode) { e.unserved = true }).also(holds(first)), "bind 101-103 to h"},
		{"not in its list, and nothing for the episode in another version", newSeasonCase().missing(1, 1, "").version(2, 1, 1, "").searched(3, 9*day).also(holds(first)).read(seasonRead{Content: "h", Keeps: []int64{1}, Until: in(day)}), "rest release"},

		// What was tried.
		{"nothing for the episode in another version", newSeasonCase().version(2, 1, 1, "a:1").missing(1, 1, "a:1").searched(3, 9*day).sent(seasonSend{Content: "a", Keeps: []int64{1}, KeepsUntil: in(day)}), "rest release"},
		{"nothing for one episode in three versions", newSeasonCase().missing(1, 2, "p:1*").version(2, 1, 1, "p:1*").version(3, 1, 1, "p:1*").sent(seasonSend{Content: "p", Keeps: []int64{1, 101, 201}, KeepsUntil: in(day)}), "get p by 2 for 2"},
		{"held, and not for the rules of another version", newSeasonCase().missing(1, 2, "").version(2, 1, 2, "h:1*").searched(3, 9*day).also(holds(first)).read(seasonRead{Content: "h", Unfit: []int64{1, 2}, Until: in(day)}), "bind 101-102 to h"},
		{"not for the rules of another version", newSeasonCase().missing(1, 1, "a:1").version(2, 1, 1, "a:1").searched(3, 9*day).sent(seasonSend{Content: "a", Unfit: map[string][]int64{"": {1}}, KeepsUntil: in(day)}), "get a by 101 for 101"},
		{"three leads that were not for the rules of another version", newSeasonCase().missing(1, 9, "p:3*").version(2, 1, 9, "p:1*").searched(3, 9*day).sent(seasonSend{Content: "p", Unfit: map[string][]int64{"": {1, 2, 3}}, KeepsUntil: in(day)}), "get p by 101 for 101-109"},
		{"nothing for the episode in a version that has its copy now", newSeasonCase().missing(1, 1, "a:1").searched(3, 9*day).sent(seasonSend{Content: "a", Keeps: []int64{101}, Episodes: []core.RatingKey{1}, KeepsUntil: in(day)}), "rest release"},
		{"not in it by a version that has its copy now", newSeasonCase().missing(1, 1, "").searched(3, 9*day).also(holds(first)).read(seasonRead{Content: "h", Keeps: []int64{101}, Episodes: []core.RatingKey{1}, Until: in(day)}), "rest release"},
		{"nothing for two episodes, one of them noted before", newSeasonCase().missing(1, 3, "p:1*").version(2, 1, 1, "p:1*").sent(seasonSend{Content: "p", Keeps: []int64{1, 2}, Episodes: []core.RatingKey{2}, KeepsUntil: in(day)}), "get p by 3 for 3"},
		{"three leads in all", newSeasonCase().missing(1, 9, "p:3* q:1*").sent(seasonSend{Content: "p", Keeps: []int64{1}, Unfit: map[string][]int64{"": {2, 3}}, KeepsUntil: in(day)}), "get q by 1 for 1-9"},

		// Too many leads that brought nothing.
		{"the first rests", newSeasonCase().missing(1, 9, "p:3*").version(2, 1, 9, "q:1*").also(rested("", day)), "get q by 101 for 101-109"},
		{"the second rests", newSeasonCase().missing(1, 9, "p:3*").version(2, 1, 9, "q:1*").also(rested("v2", day)), "get p by 1 for 1-9"},
		{"a pack for both, and the first rests", newSeasonCase().missing(1, 9, "p:3*").version(2, 1, 9, "p:1*").also(rested("", day)), "get p by 101 for 101-109"},
		{"both rest", newSeasonCase().missing(1, 9, "p:3*").version(2, 1, 9, "q:1*").also(rested("", 2*day)).also(rested("v2", day)), "wait 24h0m0s for sends"},
		{"one rests, and the other is searched for", newSeasonCase().missing(1, 9, "p:3*").version(2, 1, 9, "").also(rested("", day)), "search"},
		{"one rests, and the other was searched for often enough", newSeasonCase().missing(1, 9, "p:3*").version(2, 1, 9, "").searched(3, 9*day).also(rested("", day)), "wait 24h0m0s for sends"},
		{"one rests, and something is held", newSeasonCase().missing(1, 9, "p:3*").version(2, 1, 9, "q:1*").also(holds(map[string][]string{"h": {"", "v2"}})).also(rested("", day)), "bind 1,101,2,102,3,103,4,104,5,105,6,106,7,107,8,108,9,109 to h"},
		{"nine of one and its last at work", newSeasonCase().missing(2, 4, "e#:3").version(2, 2, 4, "f#:3").also(lead("e1", "", 1)).also(misses("", 9)), "get f2 by 102 for 102"},
		{"nine of one, and another's at work", newSeasonCase().missing(2, 4, "e#:3").version(2, 2, 4, "").also(lead("f1", "v2", 101)).also(misses("", 9)), "get e2 by 2 for 2"},
		{"nine of each, and one of each at work", newSeasonCase().missing(2, 4, "e#:3").version(2, 2, 4, "f#:3").also(lead("e1", "", 1)).also(lead("f1", "v2", 101)).also(misses("", 9)).also(misses("v2", 9)), "rest add"},

		{"places in orders of different length", newSeasonCase().missing(1, 2, "x:2* w:1*").version(2, 1, 9, "w:1*"), "get w by 101 for 101-109"},
		{"and in one order", newSeasonCase().missing(1, 9, "x:2* w:3*").version(2, 1, 2, "x:9*"), "get w by 1 for 1-9"},
	} {
		if got := nextStep(tc.c.facts).String(); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// A person blocks one episode of a pack by its number. An episode whose key does not say it
// is asked about by the number that it has in the season, or in its own story.
func TestNextStepRefusesByNumber(t *testing.T) {
	own := core.RatingKey(core.AllocatedEpisodeBase + 7)
	for _, tc := range []struct {
		name  string
		key   core.RatingKey
		about Story
		want  int // the episode of the pack that is refused
	}{
		{"a key that says it", core.EpisodeKey(1, 2, 3), Story{}, 0},
		{"a key of Ether's own", own, Story{}, 3},
		{"a story of its own", own, Story{Season: 2, Episode: 9}, 9},
	} {
		for _, held := range []bool{true, false} {
			c := newSeasonCase().missing(3, 3, "p:1*").searched(3, 9*24*time.Hour).each(func(e *missingEpisode) { e.TitleKey, e.About = tc.key, tc.about })
			c.facts.season = 2
			if held {
				c.facts.held, c.facts.holders = []string{"p"}, map[string][]string{"p": {""}}
			}
			c.facts.refusals = Refusals{refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
				is := core.ReleaseTarget{}
				if r.Target != nil {
					is = *r.Target
				}
				if tc.want == 0 {
					return is.Episode != 0 // the key says it, to whoever is asked
				}
				return is.Season == 2 && is.Episode == tc.want
			}}
			want := "rest release"
			if tc.want == 0 && held {
				want = "bind 3 to p"
			} else if tc.want == 0 {
				want = "get p by 3 for 3"
			}
			if got := nextStep(c.facts).String(); got != want {
				t.Errorf("%s, held %v: %s, want %s", tc.name, held, got, want)
			}
		}
	}
}

// Whatever the lists and whatever became of the releases, a season has something
// to do, a time, or a change to wait for; and what it did is not done again on
// what came of it, here always the worst: a torrent has nothing, a lead ends for
// its episode alone, a search finds nothing.
func TestNextStepMovesOn(t *testing.T) {
	changes := []string{SeasonWaitsAdd, SeasonWaitsPin, SeasonWaitsAddsOff, SeasonWaitsNoSource, SeasonWaitsRelease, SeasonWaitsNothing}
	later := testEpoch.Add(time.Hour)
	run := func(name func() string, f seasonFacts) {
		done := map[string]bool{}
		for range 30 {
			m := nextStep(f)
			if m.do == stepWait {
				if !m.at.After(f.now) && !slices.Contains(changes, m.waits) {
					t.Fatalf("%s: %s", name(), m)
				}
				return
			}
			if said := m.String(); done[said] {
				t.Fatalf("%s: %s once more", name(), said)
			} else {
				done[said] = true
			}
			st := seasonState{sends: slices.Clone(f.sends), reads: slices.Clone(f.reads)}
			switch m.do {
			case stepBind:
				st.noteRead(m.content, m.keeps, f.missing, nil, false, nil, f.now)
			case stepLead:
				j := Job{Kind: JobSeason, KeepID: m.episode.KeepID, TitleKey: m.episode.TitleKey, ResumeRelease: offered.Encode()}
				j.EndSeason(EndEpisode, time.Time{})
				st.leads = []seasonLead{{Job: 1, Content: m.content}}
				st.settle(map[int64]*Job{1: &j}, f.now)
			case stepSearch:
				f.missing = slices.Clone(f.missing)
				for i := range f.missing {
					f.missing[i].wait.Searches, f.missing[i].wait.Searched = 1, f.now
				}
			}
			f.sends, f.reads = st.sends, st.reads
		}
		t.Fatalf("%s: no end", name())
	}
	// Each episode lists each release not at all, or at one of two steps; each
	// release may be a pack, and is one of the first states: new, held, refused, or
	// not before a time. With off each episode may be put off too.
	all := func(episodes, releases, states int, off bool) {
		pow := func(n, k int) int {
			out := 1
			for range k {
				out *= n
			}
			return out
		}
		offs := 1
		if off {
			offs = pow(2, episodes)
		}
		for lists := range pow(3, episodes*releases) {
			for packs := range pow(2, releases) {
				for state := range pow(states, releases) {
					for off := range offs {
						f := seasonFacts{now: testEpoch, adds: true, tries: FirstTries}
						for r := range releases {
							content := string(rune('a' + r))
							switch state / pow(states, r) % states {
							case 1:
								f.held = append(f.held, content)
							case 2:
								f.sends = append(f.sends, seasonSend{Content: content, Refused: true})
							case 3:
								f.sends = append(f.sends, seasonSend{Content: content, Until: ms(later), Account: true})
							}
						}
						for n := range episodes {
							e := missingEpisode{Vacancy: Vacancy{KeepID: int64(n + 1), TitleKey: core.RatingKey(n + 1)}, wait: SeasonWait{Out: day(1), Kept: day(1)}}
							if off/pow(2, n)%2 == 1 {
								e.off = later
							}
							for r := range releases {
								if step := lists / pow(3, n*releases+r) % 3; step > 0 {
									content := string(rune('a' + r))
									e.offers = append(e.offers, seasonOffered{pick: Pick{Content: content, Release: fmt.Sprint(content, "/", n+1)}, step: step, pack: packs/pow(2, r)%2 == 1})
								}
							}
							f.missing = append(f.missing, e)
						}
						run(func() string {
							return fmt.Sprintf("%d episodes, lists %d, packs %d, state %d, off %d", episodes, lists, packs, state, off)
						}, f)
					}
				}
			}
		}
	}
	all(1, 3, 4, true)
	all(3, 1, 4, true)
	all(2, 2, 4, true)
	all(3, 2, 4, false)
	all(2, 3, 3, false)
}

// What is left of a lead that is over.
func TestSettleLeads(t *testing.T) {
	now := testEpoch.Add(time.Hour)
	later, week := now.Add(24*time.Hour), ms(now.Add(7*24*time.Hour))
	ended := func(what SeasonEnd, until time.Time, adds int, last string) *Job {
		p := offered
		j := Job{ID: 7, KeepID: 1, TitleKey: 9, Kind: JobSeason, ResumeRelease: p.Encode(), Adds: adds}
		if last != "" {
			j.Attempts = []Attempt{{ReleaseID: p.Release, Content: p.Content, Outcome: last}}
		}
		j.EndSeason(what, until)
		return &j
	}
	waited := func(j *Job) *Job {
		j.CreatedAt, j.UpdatedAt = now.Add(-SeasonJobWait), now
		return j
	}
	for _, tc := range []struct {
		name  string
		job   *Job
		sends []seasonSend // without Content
		miss  int
	}{
		{"bound", &Job{Kind: JobSeason, Status: JobDone, Adds: 1}, nil, 0},
		{"a person's", &Job{Kind: JobAdd, Status: JobParked, Adds: 1}, []seasonSend{{Until: week}}, 1},
		{"a person's that sent nothing", &Job{Kind: JobAdd, Status: JobQueued}, nil, 1},
		{"a person's, and over", &Job{Kind: JobAdd, Status: JobFailed, Adds: 1}, []seasonSend{{Until: week}}, 1},
		{"refused", ended(EndRelease, time.Time{}, 1, "refused"), []seasonSend{{Refused: true}}, 1},
		{"stalled", ended(EndAccount, later, 1, attemptStalled), []seasonSend{{Until: ms(later), Account: true}}, 1},
		{"the accounts are full", ended(EndNoRoom, later, 1, "account-full"), []seasonSend{{Until: ms(later), Account: true, Waits: true}}, 0},
		{"they were full before the send", ended(EndNoRoom, later, 0, ""), []seasonSend{{Until: ms(later), Account: true, Waits: true}}, 0},
		{"no account there any more", ended(EndAccount, later, 1, "no-account"), []seasonSend{{Until: ms(later), Account: true}}, 1},
		{"nothing is known", ended(EndAccount, later, 0, ""), []seasonSend{{Until: ms(later), Account: true}}, 1},
		{"an account said no without a send", ended(EndAccount, later, 0, attemptHeld), []seasonSend{{Until: ms(later), Account: true}}, 1},
		{"no account took it for as long as it may wait", waited(ended(EndAccount, later, 0, "")), []seasonSend{{Until: ms(later), Account: true}}, 0},
		{"the same after it was sent", waited(ended(EndAccount, later, 1, "")), []seasonSend{{Until: ms(later), Account: true}}, 1},
		{"unfit", ended(EndEpisode, time.Time{}, 0, AttemptUnfit), []seasonSend{{Unfit: map[string][]int64{"": {1}}, KeepsUntil: week}}, 1},
		{"not in it", ended(EndEpisode, time.Time{}, 1, AttemptNoFile), []seasonSend{{Keeps: []int64{1}, Episodes: []core.RatingKey{9}, KeepsUntil: week}}, 1},
		{"cancelled", &Job{KeepID: 1, Kind: JobSeason, Status: JobCancelled}, nil, 1},
		{"cancelled after it was sent", &Job{KeepID: 1, Kind: JobSeason, Status: JobCancelled, Adds: 1}, []seasonSend{{Until: week}}, 1},
		{"gone", nil, []seasonSend{{Until: week}}, 1},
	} {
		st := seasonState{leads: []seasonLead{{Job: 7, Content: hashA, Keeps: []int64{1, 2}}, {Job: 8, Content: hashB}}}
		st.settle(map[int64]*Job{7: tc.job}, now)
		for i := range tc.sends {
			tc.sends[i].Content = hashA
		}
		if len(st.leads) != 1 || st.leads[0].Job != 8 || fmt.Sprintf("%+v", st.sends) != fmt.Sprintf("%+v", tc.sends) || countOf(st.counts, "").Misses != tc.miss {
			t.Errorf("%s: %+v; want %+v", tc.name, st, tc.sends)
		}
	}

	// Another end of the same release adds to it, and what is over goes, unless the stored
	// list has it: it was tried.
	st := seasonState{leads: []seasonLead{{Job: 7, Content: hashA}}, sends: []seasonSend{{Content: hashA, Until: ms(later), Account: true, Keeps: []int64{4, 5}, KeepsUntil: ms(later)}, {Content: hashB, Until: ms(now)}}}
	st.settle(map[int64]*Job{7: ended(EndEpisode, time.Time{}, 0, AttemptUnfit)}, now)
	if st.forget(map[string]bool{hashB: true}, now); len(st.sends) != 2 {
		t.Errorf("of the list: %+v", st.sends)
	}
	st.forget(nil, now)
	if want := []seasonSend{{Content: hashA, Until: ms(later), Account: true, Keeps: []int64{4, 5}, Unfit: map[string][]int64{"": {1}}, KeepsUntil: week}}; fmt.Sprint(st.sends) != fmt.Sprint(want) {
		t.Errorf("%+v", st.sends)
	}
}

// However many accounts say no to a release, it is one lead that brought nothing, when
// it is left behind. None while another account has its turn now, or a full one may
// take it. Who said no is known for a week, and to every version: the leads are of two in turn.
func TestNoesOfARelease(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	type lead struct {
		what  SeasonEnd
		until time.Duration
		by    string // said no
		miss  int    // after it
		noes  int
		full  bool // it is one of the releases that wait for room after a no
	}
	for name, leads := range map[string][]lead{
		"one after the other":           {{EndAccount, 0, "a", 0, 1, false}, {EndAccount, 0, "b", 0, 2, false}, {EndRelease, 0, "", 1, 2, false}},
		"another cannot be asked":       {{EndAccount, HeldFor, "a", 1, 1, false}, {EndAccount, HeldFor, "", 1, 1, false}, {EndRelease, 0, "", 1, 1, false}},
		"that is found out by the next": {{EndAccount, 0, "a", 0, 1, false}, {EndAccount, HeldFor, "", 1, 1, false}, {EndAccount, HeldFor, "", 1, 1, false}},
		"another is full":               {{EndNoRoom, HeldFor, "a", 0, 1, true}, {EndNoRoom, HeldFor, "", 0, 1, false}, {EndRelease, 0, "", 1, 1, false}},
		"full, as the next finds":       {{EndAccount, 0, "a", 0, 1, false}, {EndNoRoom, HeldFor, "", 0, 1, true}, {EndNoRoom, HeldFor, "", 0, 1, false}},
		"nobody said no":                {{EndNoRoom, HeldFor, "", 0, 0, false}, {EndAccount, HeldFor, "", 1, 0, false}, {EndAccount, HeldFor, "", 2, 0, false}},
	} {
		st, now := seasonState{}, now
		for i, l := range leads {
			if i > 0 && leads[i-1].until > 0 {
				now = now.Add(HeldFor)
			}
			j := Job{KeepID: 1, Kind: JobSeason, ResumeRelease: offered.Encode(), CreatedAt: now.Add(-time.Hour), UpdatedAt: now}
			if l.by != "" {
				j.Adds, j.Attempts = 1, []Attempt{{ReleaseID: "pack", Content: hashA, Outcome: attemptFailed, Account: l.by, No: NoUncached}}
			}
			until := now.Add(l.until)
			if l.what == EndRelease {
				until = time.Time{}
			}
			j.EndSeason(l.what, until)
			st.leads = []seasonLead{{Job: 7, Content: hashA, Version: []string{"one", "another"}[i%2]}}
			st.settle(map[int64]*Job{7: &j}, now)
			all := countOf(st.counts, "one").Misses + countOf(st.counts, "another").Misses
			if got, waits := st.noes(hashA, now), len(roomWaits(st.sends, now)) > 0; all != l.miss || len(got) != l.noes || waits != l.full || len(st.noes(hashA, now.Add(ExcludedFor))) != 0 {
				t.Errorf("%s, lead %d: %d misses, noes %v; want %d, %d", name, i, all, got, l.miss, l.noes)
			}
		}
	}
}

// What is learned of a torrent by one version of an episode holds up the others only if it is
// so of the torrent: it has no file for the episode, or is of no use to anybody. That counts
// once, and also when the version that learned it misses nothing any more.
func TestWhatOneVersionLearns(t *testing.T) {
	two := func() seasonFacts { return newSeasonCase().missing(1, 1, "").version(2, 1, 1, "").facts }
	later := func(f seasonFacts) seasonFacts {
		f.missing = f.missing[1:]
		return f
	}
	for said, all := range map[Filled]bool{FilledAbsent: true, FilledUseless: true, FilledSkipped: false, FilledWaits: false, FilledUnclear: false, FilledBound: false, "": false} {
		f, st := two(), seasonState{}
		st.noteRead(hashA, []int64{1}, f.missing, map[int64]Filled{1: said}, false, nil, testEpoch)
		f.reads = st.reads
		if own := said != FilledBound && said != FilledUnclear; f.lacks(f.missing[0], hashA) != own || f.lacks(f.missing[1], hashA) != all {
			t.Errorf("read %q: the one itself %v, the other %v", said, f.lacks(f.missing[0], hashA), f.lacks(f.missing[1], hashA))
		}
		if f = later(f); f.lacks(f.missing[0], hashA) != all {
			t.Errorf("read %q, and that version has its copy: the other %v", said, !all)
		}
	}
	for _, tc := range []struct {
		what     SeasonEnd
		last     string
		own, all bool
	}{
		{EndEpisode, AttemptNoFile, true, true}, {EndEpisode, AttemptUnfit, true, false}, {EndEpisode, WrongFile, true, false},
		{EndRelease, "refused", true, true}, {EndAccount, attemptStalled, false, false}, {EndNoRoom, "", false, false},
	} {
		f, st := two(), seasonState{leads: []seasonLead{{Job: 7, Content: hashA, Keeps: []int64{1}}}}
		j := Job{ID: 7, KeepID: 1, TitleKey: 1, Kind: JobSeason, ResumeRelease: Pick{Version: 1, Source: "s", Release: "r", Content: hashA}.Encode(), Attempts: []Attempt{{ReleaseID: "r", Content: hashA, Outcome: tc.last}}}
		j.EndSeason(tc.what, testEpoch.Add(time.Hour))
		st.settle(map[int64]*Job{7: &j}, testEpoch)
		if own, all := f.bars(st.sends[0], f.missing[0]), f.bars(st.sends[0], f.missing[1]); own != tc.own || all != tc.all {
			t.Errorf("%s: the one itself %v, the other %v", tc.last, own, all)
		}
		if f = later(f); f.bars(st.sends[0], f.missing[0]) != tc.all {
			t.Errorf("%s, and that version has its copy: the other %v", tc.last, !tc.all)
		}
	}

	// Ten leads of one rest it alone, and a copy that one gets says nothing of the other's.
	f, st := two(), seasonState{}
	f.missing[0].offers, f.missing[1].offers = []seasonOffered{{pick: Pick{Content: hashA}}}, []seasonOffered{{pick: Pick{Content: hashB}}}
	count := func() {
		for _, v := range []string{"", "v2"} {
			st.setCount(countOf(st.counts, v).after([]int64{1}, nil, []int64{1}, FirstTries, testEpoch))
		}
	}
	count()
	for n, version := range slices.Concat(slices.Repeat([]string{"v2"}, FirstTries), []string{""}) {
		st.leads = []seasonLead{{Job: 7, Content: fmt.Sprint(n), Version: version}}
		st.settle(map[int64]*Job{7: {Kind: JobSeason, Status: JobCancelled}}, testEpoch)
	}
	count()
	if own, other := countOf(st.counts, "v2"), countOf(st.counts, ""); own.RestsUntil == 0 || other.RestsUntil != 0 || other.Misses != 1 {
		t.Errorf("ten leads of one: %+v, the other %+v", own, other)
	}
	if f.counts = st.counts; nextStep(f).content != hashA {
		t.Errorf("one rests, and the other: %+v", nextStep(f))
	}
	st.leads = []seasonLead{{Job: 7, Content: hashA}}
	st.settle(map[int64]*Job{7: {Kind: JobSeason, Status: JobDone}}, testEpoch)
	if own, other := countOf(st.counts, "v2"), countOf(st.counts, ""); own.Misses != FirstTries || other.Misses != 0 {
		t.Errorf("a copy for one: the other %+v, itself %+v", own, other)
	}
}

// When the leads without a copy begin to count anew.
func TestCountLeads(t *testing.T) {
	for _, tc := range []struct {
		name               string
		misses             int
		rests              time.Time
		missing, held, all []int64
		want               int
		rest               bool
		known              []int64
	}{
		{"nothing new", 9, time.Time{}, []int64{1, 2, 3}, []int64{4}, []int64{1, 2, 3, 4}, 9, false, []int64{1, 2, 3}},
		{"the tenth", 10, time.Time{}, []int64{1, 2, 3}, nil, []int64{1, 2, 3}, 10, true, []int64{1, 2, 3}},
		{"one has a copy", 10, time.Time{}, []int64{1, 2}, []int64{3}, []int64{1, 2, 3}, 0, false, []int64{1, 2}},
		{"one more is missing", 10, time.Time{}, []int64{1, 2, 3, 5}, nil, []int64{1, 2, 3, 5}, 0, false, []int64{1, 2, 3, 5}},
		{"one has a job", 9, time.Time{}, []int64{1, 2}, nil, []int64{1, 2, 3}, 9, false, []int64{1, 2, 3}},
		{"one is not wanted any more", 9, time.Time{}, []int64{1, 2}, nil, []int64{1, 2}, 9, false, []int64{1, 2}},
		{"it rests", 10, testEpoch.Add(time.Hour), []int64{1, 2, 3}, nil, []int64{1, 2, 3}, 10, true, []int64{1, 2, 3}},
		{"it has rested", 10, testEpoch, []int64{1, 2, 3}, nil, []int64{1, 2, 3}, 0, false, []int64{1, 2, 3}},
	} {
		c := leadCount{Misses: tc.misses, RestsUntil: ms(tc.rests), Known: []int64{1, 2, 3}}.after(tc.missing, tc.held, tc.all, FirstTries, testEpoch)
		if c.Misses != tc.want || c.RestsUntil != 0 != tc.rest || !slices.Equal(c.Known, tc.known) {
			t.Errorf("%s: %+v", tc.name, c)
		}
	}
}

// What a reading leaves, and for how long.
func TestNoteRead(t *testing.T) {
	st := seasonState{}
	at := testEpoch
	read := func(keeps []int64, got map[int64]Filled, failed bool) seasonRead {
		st.noteRead("h", keeps, newSeasonCase().missing(1, 5, "").facts.missing, got, failed, []int64{3}, at)
		return st.reads[0]
	}
	read([]int64{1, 2, 3}, map[int64]Filled{1: FilledUnclear, 2: FilledAbsent, 3: FilledSkipped}, false)
	for i, wait := range []time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour, nothingFor} {
		got := st.reads[0]
		if i > 0 {
			at = fromMS(got.Again)
			got = read([]int64{1}, map[int64]Filled{1: FilledUnclear}, i == 2)
		}
		if got.Unclear != i+1 || got.Again != ms(at.Add(wait)) || got.Until != ms(testEpoch.Add(nothingFor)) || !slices.Equal(got.Keeps, []int64{2}) || !slices.Equal(got.Unsure, []int64{1}) {
			t.Errorf("reading %d: %+v", i, got)
		}
	}
	// The one asked for last comes last, and a clear answer for another leaves it.
	if got := read([]int64{4, 5}, map[int64]Filled{4: FilledUnclear, 5: FilledAbsent}, false); !slices.Equal(got.Unsure, []int64{1, 4}) || !slices.Equal(got.Keeps, []int64{2, 5}) {
		t.Errorf("two more: %+v", got)
	}
	if got := read([]int64{1}, map[int64]Filled{1: FilledUnclear}, false); !slices.Equal(got.Unsure, []int64{4, 1}) {
		t.Errorf("once more: %+v", got)
	}
	if got := read([]int64{4}, nil, false); !slices.Equal(got.Unsure, []int64{1}) || got.Unclear == 0 {
		t.Errorf("one is clear: %+v", got)
	}
	if got := read([]int64{1}, map[int64]Filled{1: FilledBound}, false); len(got.Unsure) != 0 || got.Unclear != 0 || got.Again != 0 {
		t.Errorf("all are: %+v", got)
	}
	at = testEpoch.Add(nothingFor)
	if got := read([]int64{7}, nil, false); len(got.Keeps)+len(got.Episodes) != 0 || !slices.Equal(got.Unfit, []int64{7}) || got.Until != ms(at.Add(nothingFor)) || len(st.reads) != 1 {
		t.Errorf("a week later: %+v", got)
	}
}

// Of what was refused the newest stay.
func TestSettleRefused(t *testing.T) {
	st := seasonState{}
	for i := range maxRefused + 2 {
		j := Job{Kind: JobSeason, ResumeRelease: offered.Encode()}
		j.EndSeason(EndRelease, time.Time{})
		st.leads = []seasonLead{{Job: 1, Content: fmt.Sprint(i % (maxRefused + 1))}} // the last one is the first again
		st.settle(map[int64]*Job{1: &j}, testEpoch)
	}
	if n := len(st.sends); n != maxRefused || st.sends[0].Content != "2" || st.sends[n-1].Content != "0" {
		t.Errorf("%d, from %+v to %+v", n, st.sends[0], st.sends[n-1])
	}
}

// What is known of an NZB goes with it, whether the stored list names it or a feed brought it.
// Of a torrent that was tried only the list's still says that.
func TestForgetSends(t *testing.T) {
	for name, tc := range map[string]struct {
		send          seasonSend
		listed, other bool // it stays when the list names it, or does not
	}{
		"nothing":                 {seasonSend{}, false, false},
		"refused":                 {seasonSend{Refused: true}, true, true},
		"it still waits":          {seasonSend{Until: ms(testEpoch.Add(time.Hour)), Waits: true}, true, true},
		"it waited":               {seasonSend{Until: ms(testEpoch), Waits: true}, false, false},
		"it was tried":            {seasonSend{Until: ms(testEpoch)}, true, false},
		"it is saved":             {seasonSend{Saved: true}, true, true},
		"nobody can prove it":     {seasonSend{Saved: true, Unproven: []core.RatingKey{ep(1)}}, true, true},
		"it was of no use before": {seasonSend{KeepsUntil: ms(testEpoch)}, true, false},
	} {
		tc.send.Content = "one"
		for listed, stays := range map[bool]bool{true: tc.listed, false: tc.other} {
			st := seasonState{sends: []seasonSend{tc.send}}
			st.forget(map[string]bool{"one": listed}, testEpoch)
			if got := len(st.sends) == 1; got != stays {
				t.Errorf("%s, listed %t: it stays %t", name, listed, got)
			}
		}
	}
	st, listed := seasonState{}, map[string]bool{"0": true}
	for i := range maxSaved + 3 {
		st.send(fmt.Sprint(i)).Saved = true
	}
	st.forget(listed, testEpoch)
	if n := len(st.sends); n != maxSaved+1 || st.sends[0].Content != "0" || st.sends[1].Content != "3" {
		t.Errorf("%d stay, from %s and %s", n, st.sends[0].Content, st.sends[1].Content)
	}
}

// A lead that waited its whole time for an account is no try of the season's, but one that
// an account had said no to before is, once.
func TestLeadsThatWaitedOut(t *testing.T) {
	now := testEpoch
	for name, tc := range map[string]struct {
		noes   []AccountNo
		misses int
	}{
		"nobody was asked": {nil, 0},
		"one said no":      {[]AccountNo{{Account: "one", No: "refused", Until: ms(now.Add(time.Hour))}}, 1},
		"long ago":         {[]AccountNo{{Account: "one", No: "refused", Until: ms(now.Add(-time.Hour))}}, 0},
	} {
		var st seasonState
		if st.leads = []seasonLead{{Job: 1, Content: hashA}}; tc.noes != nil {
			st.send(hashA).No = tc.noes
		}
		j := Job{ID: 1, Kind: JobSeason, Status: JobFailed, CreatedAt: now.Add(-SeasonJobWait), UpdatedAt: now,
			ResumeRelease: Pick{Version: 1, Source: "ix", Release: "r", Content: hashA, End: EndAccount, EndUntil: ms(now.Add(time.Hour))}.Encode()}
		if !j.waitedOut() {
			t.Fatal(name, "is not one")
		}
		if st.settle(map[int64]*Job{1: &j}, now); countOf(st.counts, "").Misses != tc.misses || len(st.leads) != 0 {
			t.Errorf("%s: %+v, want %d misses", name, st.counts, tc.misses)
		}
	}
}

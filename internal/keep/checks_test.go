package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// What follows from a look at a file of a kept NZB, one look after the other.
func TestNZBCheckNext(t *testing.T) {
	const day = 24 * time.Hour
	type look struct {
		after  time.Duration // since the one before
		set    string        // default "s"
		result NZBResult

		on     string // the set it counts as found on
		status RouteStatus
		seen   bool // found now
		missed bool
		due    time.Duration
		whole  bool // the next one asks for everything
		why    string
	}
	there, sample := NZBResult{Answer: NZBThere, Whole: true}, NZBResult{Answer: NZBThere}
	gone := NZBResult{Answer: NZBGone, Whole: true, Article: &NZBArticle{File: 1, Part: 2, ID: "x"}}
	fresh, ahead := gone, gone
	fresh.Posted, ahead.Posted = testEpoch, testEpoch.Add(2*day)
	troubled := gone
	troubled.Answer = NZBTroubled
	unsure, unread := NZBResult{Answer: NZBUnsure, Whole: true}, NZBResult{Answer: NZBUnread}
	present, lost := RoutePresent, RouteGone
	first := look{after: day, result: gone, on: "s", status: present, missed: true, due: time.Hour, whole: true, why: NZBWhyMissing}
	loss := look{after: time.Hour, result: gone, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}
	silent := func(after, due time.Duration) look {
		return look{after: after, on: "s", status: present, due: due, why: NZBWhySilent}
	}
	trouble := func(after, due time.Duration) look {
		return look{after: after, result: troubled, on: "s", status: present, due: due, whole: true, why: NZBWhyTrouble}
	}
	good := look{after: time.Hour, result: there, on: "s", status: present, seen: true, due: 30 * day}
	for name, looks := range map[string][]look{
		"found":            {{after: day, result: sample, on: "s", status: present, seen: true, due: 30 * day}},
		"missing twice":    {first, loss},
		"asked too early":  {first, {after: 20 * time.Minute, result: gone, on: "s", status: present, missed: true, due: 40 * time.Minute, whole: true, why: NZBWhyMissing}, {after: 40 * time.Minute, result: gone, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}},
		"missing and back": {first, good, first},
		"lost and back":    {first, loss, {after: 7 * day, result: gone, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}, good, first},
		"no answer":        {silent(day, 30*time.Minute), silent(time.Hour, time.Hour), silent(time.Hour, 2*time.Hour), silent(2*time.Hour, 4*time.Hour), silent(4*time.Hour, 8*time.Hour), silent(8*time.Hour, 16*time.Hour), silent(day, day), silent(day, day), good, silent(day, 30*time.Minute)},
		"no answer between two misses": {first, {after: time.Hour, on: "s", status: present, missed: true, due: 30 * time.Minute, whole: true, why: NZBWhyMissing},
			{after: 30 * time.Minute, result: gone, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}},
		"others are missing too": {trouble(day, 30*time.Minute), trouble(time.Hour, time.Hour), trouble(22*time.Hour, time.Hour), // a day after the first
			{after: time.Hour, result: troubled, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}},
		"others were missing, and are there now": {trouble(day, 30*time.Minute), {after: 30 * time.Hour, result: gone, on: "s", status: present, missed: true, due: time.Hour, whole: true, why: NZBWhyMissing}, loss},
		"trouble at the second look":             {first, {after: time.Hour, result: troubled, on: "s", status: present, missed: true, due: 30 * time.Minute, whole: true, why: NZBWhyTrouble}, {after: 30 * time.Minute, result: gone, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}},
		"a new post, until every server has it": {{after: 15 * time.Minute, result: fresh, on: "s", status: present, missed: true, due: time.Hour, whole: true, why: NZBWhyMissing},
			{after: time.Hour, result: fresh, on: "s", status: present, missed: true, due: 45 * time.Minute, whole: true, why: NZBWhyMissing}, {after: 45 * time.Minute, result: fresh, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}},
		"a post dated ahead":                {{after: day, result: ahead, on: "s", status: present, missed: true, due: time.Hour, whole: true, why: NZBWhyMissing}, {after: time.Hour, result: ahead, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}},
		"trouble that was over begins anew": {trouble(day, 30*time.Minute), good, trouble(25*time.Hour, 30*time.Minute)},
		"a missing article on another set":  {first, {after: time.Hour, set: "o", result: gone, on: "s", status: present, missed: true, due: time.Hour, whole: true, why: NZBWhyMissing}, {after: time.Hour, set: "o", result: gone, on: "o", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}},
		"trouble on another set":            {trouble(day, 30*time.Minute), {after: 25 * time.Hour, set: "o", result: troubled, on: "s", status: present, due: 30 * time.Minute, whole: true, why: NZBWhyTrouble}},
		"found on another set":              {{after: day, set: "o", result: sample, on: "o", status: present, seen: true, due: 30 * day}},
		"no answer on another set":          {{after: day, set: "o", on: "s", status: present, due: 30 * time.Minute, why: NZBWhySilent}},
		"not to be proven":                  {{after: day, result: unsure, on: "s", status: present, due: 30 * day, why: NZBWhyUnproven}, {after: day, result: sample, on: "s", status: present, seen: true, due: 30 * day, why: NZBWhyUnproven}, good},
		"not to be proven after a missing article": {first, {after: time.Hour, result: unsure, on: "s", status: present, missed: true, due: 30 * time.Minute, whole: true, why: NZBWhyUnproven},
			{after: 30 * time.Minute, result: gone, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyMissing}},
		"cannot be read": {{after: day, result: unread, on: "s", status: present, due: 30 * time.Minute, why: NZBWhyUnread}, {after: 7*day - 20*time.Minute, result: unread, on: "s", status: present, due: 20 * time.Minute, why: NZBWhyUnread},
			{after: 20 * time.Minute, result: unread, on: "s", status: present, missed: true, due: time.Hour, whole: true, why: NZBWhyUnread}, {after: time.Hour, result: unread, on: "s", status: lost, missed: true, due: 7 * day, whole: true, why: NZBWhyUnread}},
		"can be read again": {{after: day, result: unread, on: "s", status: present, due: 30 * time.Minute, why: NZBWhyUnread}, good, {after: 7 * day, result: unread, on: "s", status: present, due: 30 * time.Minute, why: NZBWhyUnread}},
		"no answer while it cannot be read": {{after: day, result: unread, on: "s", status: present, due: 30 * time.Minute, why: NZBWhyUnread}, {after: day, on: "s", status: present, due: time.Hour, why: NZBWhyUnread},
			{after: 6 * day, result: unread, on: "s", status: present, missed: true, due: time.Hour, whole: true, why: NZBWhyUnread}},
	} {
		t.Run(name, func(t *testing.T) {
			now := testEpoch
			c := NZBCheck{Set: "s", Asked: "s", Status: RoutePresent, SeenAt: now, CheckedAt: now}
			for i, l := range looks {
				now = now.Add(l.after)
				if l.set == "" {
					l.set = "s"
				}
				n := c.next(l.set, l.result, now, 1)
				if n.set != l.on || n.asked != l.set || n.status != l.status || n.seen.Equal(now) != l.seen || n.missed.IsZero() == l.missed || n.due.Sub(now) != l.due || n.state.Whole != l.whole || n.state.Why != l.why {
					t.Fatalf("look %d: %+v, due in %v", i+1, n, n.due.Sub(now))
				}
				if parseNZBState(n.state.encode()).encode() != n.state.encode() {
					t.Fatal("not stored as it is")
				}
				c.Set, c.Asked, c.Status, c.SeenAt, c.CheckedAt, c.missed, c.State = n.set, n.asked, n.status, n.seen, now, n.missed, n.state
			}
		})
	}
}

// What each answer makes of what was known before. One that proves nothing (NZBUnsure)
// changes none of it: only the next look and the reason.
func TestNZBCheckAnswers(t *testing.T) {
	const day = 24 * time.Hour
	now := testEpoch.Add(10 * day)
	seen, missed := testEpoch, now.Add(-time.Hour)
	article := &NZBArticle{Part: 1, ID: "x"}
	miss := NZBState{Whole: true, Article: article, Why: NZBWhyMissing}
	unread := NZBState{Whole: true, Why: NZBWhyUnread, Unread: ms(now.Add(-8 * day))}
	back := miss
	back.Missed = ms(missed)
	trouble := NZBState{Whole: true, Article: article, Why: NZBWhyTrouble, Waits: 2, Trouble: ms(now.Add(-2 * time.Hour))}
	// A row says "set status, seen, missed, why, due", for when it was seen and missed: "old" as
	// before, "now", or "never".
	for _, tc := range []struct {
		name                        string
		known                       NZBCheck
		there, unsure, silent, gone string
	}{
		{"found, same providers", NZBCheck{Set: "s", Status: RoutePresent, SeenAt: seen},
			"s present now never '' 720h", "s present old never 'unproven' 720h", "s present old never 'no-answer' 30m", "s present old now 'articles-missing' 1h"},
		{"never seen, same providers", NZBCheck{Set: "s", Status: RoutePresent},
			"s present now never '' 720h", "s present never never 'unproven' 720h", "s present never never 'no-answer' 30m", "s present never now 'articles-missing' 1h"},
		{"found, new providers", NZBCheck{Set: "o", Status: RoutePresent, SeenAt: seen},
			"s present now never '' 720h", "o present old never 'unproven' 30m", "o present old never 'no-answer' 30m", "o present old now 'articles-missing' 1h"},
		{"never seen, new providers", NZBCheck{Set: "o", Status: RoutePresent},
			"s present now never '' 720h", "o present never never 'unproven' 30m", "o present never never 'no-answer' 30m", "o present never now 'articles-missing' 1h"},
		{"missed once, same providers", NZBCheck{Set: "s", Status: RoutePresent, SeenAt: seen, missed: missed, State: miss},
			"s present now never '' 720h", "s present old old 'unproven' 30m", "s present old old 'articles-missing' 30m", "s gone old old 'articles-missing' 168h"},
		// What the old ones lacked says nothing of the new ones.
		{"missed once, new providers", NZBCheck{Set: "o", Asked: "o", Status: RoutePresent, SeenAt: seen, missed: missed, State: miss},
			"s present now never '' 720h", "o present old never 'unproven' 30m", "o present old never 'articles-missing' 30m", "o present old now 'articles-missing' 1h"},
		{"missed once, new providers asked", NZBCheck{Set: "o", Status: RoutePresent, SeenAt: seen, missed: missed, State: miss},
			"s present now never '' 720h", "o present old old 'unproven' 30m", "o present old old 'articles-missing' 30m", "s gone old old 'articles-missing' 168h"},
		{"missed once, and back to those providers", NZBCheck{Set: "s", Asked: "o", Status: RoutePresent, SeenAt: seen, State: back},
			"s present now never '' 720h", "s present old old 'unproven' 30m", "s present old old 'articles-missing' 30m", "s gone old old 'articles-missing' 168h"},
		// Whatever the look says of the articles, the NZB was read.
		{"missed once, for it could not be read", NZBCheck{Set: "s", Status: RoutePresent, SeenAt: seen, missed: missed, State: unread},
			"s present now never '' 720h", "s present old never 'unproven' 720h", "s present old old 'unreadable' 30m", "s present old now 'articles-missing' 1h"},
		{"others missing too", NZBCheck{Set: "s", Status: RoutePresent, SeenAt: seen, State: trouble},
			"s present now never '' 720h", "s present old never 'unproven' 720h", "s present old never 'provider-trouble' 2h", "s present old now 'articles-missing' 1h"},
		{"lost, same providers", NZBCheck{Set: "s", Status: RouteGone, SeenAt: seen, missed: missed, State: miss},
			"s present now never '' 720h", "s gone old old 'articles-missing' 168h", "s gone old old 'articles-missing' 168h", "s gone old old 'articles-missing' 168h"},
		{"lost, new providers", NZBCheck{Set: "o", Asked: "o", Status: RouteGone, SeenAt: seen, missed: missed, State: miss},
			"s present now never '' 720h", "o gone old never 'articles-missing' 168h", "o gone old never 'articles-missing' 168h", "s gone old now 'articles-missing' 168h"},
	} {
		if tc.known.Asked == "" {
			tc.known.Asked = "s"
		}
		for answer, want := range map[NZBAnswer]string{NZBThere: tc.there, NZBUnsure: tc.unsure, NZBSilent: tc.silent, NZBGone: tc.gone} {
			n := tc.known.next("s", NZBResult{Answer: answer, Whole: true, Article: article}, now, 1)
			when := func(at, old time.Time) string {
				switch {
				case at.IsZero():
					return "never"
				case at.Equal(now):
					return "now"
				case at.Equal(old):
					return "old"
				}
				return at.String()
			}
			due := strings.TrimSuffix(strings.TrimSuffix(n.due.Sub(now).String(), "0s"), "h0m") // 1h0m0s
			if strings.HasSuffix(n.due.Sub(now).String(), "h0m0s") {
				due += "h"
			}
			if got := fmt.Sprintf("%s %s %s %s '%s' %s", n.set, n.status, when(n.seen, tc.known.SeenAt), when(n.missed, missed), n.state.Why, due); got != want {
				t.Errorf("%s, answer %d: %s, want %s", tc.name, answer, got, want)
			}
			// A miss of the providers that it was found on is kept while others are asked.
			away := int64(0)
			if tc.known.Set == "o" && tc.known.Asked == "o" && !tc.known.missed.IsZero() && n.set == "o" {
				away = ms(missed)
			}
			if n.state.Missed != away {
				t.Errorf("%s, answer %d: missed before at %d, want %d", tc.name, answer, n.state.Missed, away)
			}
			if answer == NZBUnsure && (n.state.Whole != tc.known.State.Whole || n.state.Article != tc.known.State.Article || n.state.Trouble != 0 || n.state.Unread != 0) {
				t.Errorf("%s: %+v is left of %+v", tc.name, n.state, tc.known.State)
			}
		}
	}
	// Described otherwise than when it was proven, it is not ready, and soon looked at again.
	c := NZBCheck{Set: "s", Asked: "s", Status: RoutePresent, SeenAt: seen}
	if n := c.next("s", NZBResult{Answer: NZBUnsure, Whole: true, Proof: &Binding{}}, now, 1); n.due.Sub(now) != 30*time.Minute {
		t.Errorf("described otherwise: due in %v", n.due.Sub(now))
	}
}

// A copy that nobody can prove, one look after the other.
func TestNZBUnprovenForLong(t *testing.T) {
	const day = 24 * time.Hour
	article := &NZBArticle{ID: "x"}
	unsure, troubled := NZBResult{Answer: NZBUnsure, Whole: true}, NZBResult{Answer: NZBTroubled, Whole: true, Article: article}
	begin := testEpoch.Add(day)
	c, now := NZBCheck{}, begin
	look := func(set string, r NZBResult) {
		n := c.next(set, r, now, 1)
		c.Set, c.Asked, c.Status, c.SeenAt, c.missed, c.State = n.set, n.asked, n.status, n.seen, n.missed, n.state
		now = n.due
	}
	for _, tc := range []struct {
		set         string
		first       *NZBResult
		least, most int // looks in 60 days
	}{{"s", nil, 2, 3}, {"o", nil, 10, 14}, {"s", &troubled, 2, 4}} {
		c, now = NZBCheck{Set: "s", Asked: "s", Status: RoutePresent, SeenAt: testEpoch}, begin
		if tc.first != nil {
			look(tc.set, *tc.first)
		}
		looks := 0
		for ; now.Before(begin.Add(60 * day)); looks++ {
			look(tc.set, unsure)
		}
		if looks < tc.least || looks > tc.most {
			t.Errorf("on %q: %d looks in 60 days, want %d to %d", tc.set, looks, tc.least, tc.most)
		}
		// Trouble that comes weeks later is a new one, and no loss at once.
		if look(tc.set, troubled); c.Status != RoutePresent || !c.missed.IsZero() {
			t.Errorf("on %q: lost at one look: %+v", tc.set, c)
		}
	}
}

// What nobody could prove does not make a title ready, nor bring one back.
func TestNZBUnprovenIsNotReady(t *testing.T) {
	const day = 24 * time.Hour
	ctx, p := t.Context(), newPosts(t)
	set := "s"
	p.lossesOf(&set)
	key, films := p.keep("s", "a.mkv")
	film, unsure := films[0], NZBResult{Answer: NZBUnsure, Whole: true}
	p.look(key, "a.mkv", "s", unsure)
	p.state(film, "s", "ready")

	// On new providers it is not, until it is found there. It is asked again soon.
	p.look(key, "a.mkv", "o", unsure)
	p.state(film, "o", "not-held/unconfirmed")
	if n := p.row(film, "o").NZB; !n.Moved || !n.SeenAt.IsZero() || n.Why != NZBWhyUnproven || n.Next.Sub(p.clock.db) != 30*time.Minute {
		t.Errorf("%+v", n)
	}
	if _, wait, ok := p.next("o"); ok || wait != 30*time.Minute {
		t.Error("next:", wait, ok)
	}
	p.look(key, "a.mkv", "o", NZBResult{Answer: NZBThere, Whole: true})
	p.state(film, "o", "ready")

	// A first miss stays one, and the next makes the loss, which stays one too.
	set = "o"
	gone := NZBResult{Answer: NZBGone, Whole: true, Article: &NZBArticle{ID: "x"}}
	p.look(key, "a.mkv", "o", gone)
	p.clock.db = p.clock.db.Add(time.Hour)
	p.look(key, "a.mkv", "o", unsure)
	p.state(film, "o", "not-held/unconfirmed")
	p.clock.db = p.clock.db.Add(time.Hour)
	p.look(key, "a.mkv", "o", gone)
	wantLosses(t, p.s, "missing twice", "1 articles due")
	p.clock.db = p.clock.db.Add(7 * day)
	p.look(key, "a.mkv", "o", unsure)
	wantLosses(t, p.s, "lost and not proven", "1 articles due")
	if _, here, err := p.s.LostNZB(ctx, key, "a.mkv", "o"); err != nil || !here {
		t.Error("taken again")
	}

	// Its miss stays while other providers are asked, whatever they say short of having it,
	// and the title is not ready when the first ones come back. They have to say it, and
	// whoever shows or plays it hears of it.
	told := 0
	defer p.s.OnEvidence(func(context.Context, []string) { told++ })()
	for i, answer := range []NZBAnswer{NZBUnsure, NZBSilent, NZBUnsure} {
		file := fmt.Sprintf("d%d.mkv", i)
		key, films := p.keep("s", file)
		p.look(key, file, "s", gone)
		p.look(key, file, "o", NZBResult{Answer: answer, Whole: true})
		p.state(films[0], "o", "not-held/unconfirmed")
		p.state(films[0], "s", "not-held/unconfirmed")
		if n := p.row(films[0], "s").NZB; n.Why != NZBWhyMissing || !n.Next.IsZero() {
			t.Errorf("back again: %+v", n)
		}
		if i == 2 {
			p.look(key, file, "s", unsure)
			p.state(films[0], "s", "not-held/unconfirmed")
		}
		told = 0
		p.look(key, file, "s", NZBResult{Answer: NZBThere, Whole: true})
		if p.state(films[0], "s", "ready"); told == 0 {
			t.Error("nobody hears that it is ready again")
		}
		told = 0
		p.look(key, file, "s", NZBResult{Answer: NZBThere, Whole: true})
		if told != 0 {
			t.Error("told of nothing")
		}
	}

	// Described otherwise since, the new description is not proven by it.
	key, films = p.keep("o", "b.mkv")
	check(t, p.v.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{postedFile("b.mkv", 7)}}))
	proof := Binding{FilePath: "b.mkv", FileSize: 1 << 20}
	if !proof.Verify(ctx, p.v, key) {
		t.Fatal("not covered")
	}
	unsure.Proof = &proof
	p.look(key, "b.mkv", "o", unsure)
	p.state(films[0], "o", "not-held/unconfirmed")
	if n := p.row(films[0], "o").NZB; n.Why != NZBWhyUnproven {
		t.Errorf("described otherwise and not proven: %+v", n)
	}
	p.look(key, "b.mkv", "o", NZBResult{Answer: NZBThere, Whole: true, Proof: &proof})
	p.state(films[0], "o", "ready")
}

// What is known of a file after an answer is the same whether a look at it says so or the
// check before another title is bound to it. Without proof nothing gets better by it, and
// nobody is bound to a file that is lost.
func TestNZBEvidenceOfAnotherTitle(t *testing.T) {
	const day = 24 * time.Hour
	gone, unsure := NZBResult{Answer: NZBGone, Whole: true, Article: &NZBArticle{ID: "x"}}, NZBResult{Answer: NZBUnsure, Whole: true}
	for _, tc := range []struct {
		name   string
		before func(p *posts, key vault.Key)
		// The title that had the file before, on the present providers "s": its state, why
		// it is in doubt, and when the file was seen there. After a check that found
		// it, all are "ready '' now".
		unproven string
		refused  bool // nobody else gets it without proof
		due      bool // a look that was due is still made
		// The same after another title got the file with proof, if that says less of it.
		first string
	}{
		{name: "seen", before: func(*posts, vault.Key) {}, unproven: "ready 'unproven' before"},
		{name: "unproven", before: func(p *posts, key vault.Key) {
			must(p.db.ExecContext(p.t.Context(), `UPDATE keep_routes SET seen_at=0`))
			p.look(key, "a.mkv", "s", unsure)
		}, unproven: "ready 'unproven' never"},
		{name: "missed", before: func(p *posts, key vault.Key) { p.look(key, "a.mkv", "s", gone) }, unproven: "not-held/unconfirmed 'unproven' before", due: true},
		{name: "lost", before: func(p *posts, key vault.Key) { p.miss(key, "a.mkv", "s") }, unproven: "needs-you/gone-from-account 'articles-missing' before", refused: true},
		{name: "seen on others", before: func(p *posts, key vault.Key) {
			p.look(key, "a.mkv", "o", NZBResult{Answer: NZBThere, Whole: true})
		}, unproven: "not-held/unconfirmed 'unproven' never"},
		{name: "unproven on others", before: func(p *posts, key vault.Key) {
			p.look(key, "a.mkv", "o", unsure)
		}, unproven: "ready 'unproven' before", due: true},
		{name: "missed on others", before: func(p *posts, key vault.Key) {
			p.look(key, "a.mkv", "o", NZBResult{Answer: NZBThere, Whole: true})
			p.look(key, "a.mkv", "o", gone)
		}, unproven: "not-held/unconfirmed 'unproven' never", due: true},
		{name: "lost on others", before: func(p *posts, key vault.Key) { p.miss(key, "a.mkv", "o") }, unproven: "not-held/unconfirmed 'articles-missing' never", refused: true},
		{name: "a play missed an article", before: func(p *posts, key vault.Key) {
			must(p.s.MissedArticle(p.t.Context(), key, &NZBArticle{File: 1, ID: "played"}, []string{"a.mkv"}))
		}, unproven: "ready 'unproven' before", due: true},
		{name: "in doubt, and then not to be read", before: func(p *posts, key vault.Key) {
			p.look(key, "a.mkv", "s", unsure)
			p.look(key, "a.mkv", "s", NZBResult{Answer: NZBUnread})
		}, unproven: "ready 'unproven' before", due: true},
		{name: "in doubt on others, and then not to be read", before: func(p *posts, key vault.Key) {
			p.look(key, "a.mkv", "o", unsure)
			p.look(key, "a.mkv", "o", NZBResult{Answer: NZBUnread})
		}, unproven: "ready 'unproven' before", due: true},
		{name: "described otherwise", before: func(p *posts, key vault.Key) { p.describe(key, "a.mkv", 7) },
			unproven: "not-held/unconfirmed 'unproven' before", refused: true, due: true, first: "not-held/unconfirmed 'file-changed' now"},
		{name: "two more routes", before: func(p *posts, _ vault.Key) { p.routes("s", "a", "z") }, unproven: "ready 'unproven' before"},
		{name: "two more routes, all on others", before: func(p *posts, key vault.Key) {
			p.look(key, "a.mkv", "o", NZBResult{Answer: NZBThere, Whole: true})
			p.routes("o", "a", "z")
		}, unproven: "not-held/unconfirmed 'unproven' never"},
	} {
		for _, proven := range []bool{true, false} {
			for _, by := range []string{"a look", "a binding"} {
				t.Run(fmt.Sprintf("%s, %s, proven %v", tc.name, by, proven), func(t *testing.T) {
					p := newPosts(t)
					set := "s"
					p.lossesOf(&set)
					key, films := p.keep("s", "a.mkv")
					begin := p.clock.db
					tc.before(p, key)
					p.clock.db = begin.Add(day / 2)
					known := must(p.s.nzbChecks(t.Context(), nzbSelect))[0].State
					p.n++
					other := must(p.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(p.n)}, owner))
					says := func(k Keep) string {
						r, seen := p.row(k, "s"), "never"
						if r.NZB == nil {
							return r.State.String()
						}
						switch at := r.NZB.SeenAt; {
						case at.Equal(p.clock.db):
							seen = "now"
						case at.Equal(begin):
							seen = "before"
						case !at.IsZero():
							seen = at.String()
						}
						return fmt.Sprintf("%s '%s' %s", r.State, r.NZB.Why, seen)
					}
					want := tc.unproven
					if proven {
						want = "ready '' now"
					} else if tc.refused && by == "a binding" {
						want = says(films[0]) // nothing was written
					}
					if by == "a look" {
						r := unsure
						if proven {
							r.Answer = NZBThere
						}
						if tc.name == "described otherwise" {
							r.Proof = p.proof(key, "a.mkv")
						}
						p.look(key, "a.mkv", "s", r)
					} else if err := p.bind(other, key, "a.mkv", "s", proven); !proven && tc.refused != errors.Is(err, ErrStale) || (proven || !tc.refused) && err != nil {
						t.Fatal("bound:", err)
					}
					first := want
					if by == "a binding" && proven && tc.first != "" {
						first = tc.first
					}
					if got := says(films[0]); got != first {
						t.Errorf("%s, want %s", got, first)
					}
					if by == "a binding" && !proven && tc.refused {
						if got := says(other); got != "not-held/looking" {
							t.Errorf("the other title: %s", got)
						}
						return
					}
					if found := must(p.s.nzbChecks(t.Context(), nzbRoutes)); len(found) != 1 || found[0].Doubtful() == proven {
						t.Errorf("%d routes, %+v", len(found), found[0].State)
					}
					if by == "a look" {
						return
					}
					if got := says(other); got != want {
						t.Errorf("the other title: %s, want %s", got, want)
					}
					// It is asked for what it was to find out.
					if c, _, ok := p.next("s"); ok != tc.due || ok && (c.State.Whole != known.Whole || !reflect.DeepEqual(c.State.Article, known.Article)) {
						t.Errorf("due %v: %+v", ok, c)
					}
				})
			}
		}
	}
	// Nothing was known of the file.
	for want, proven := range map[string]bool{"": true, NZBWhyUnproven: false} {
		p := newPosts(t)
		key, _ := p.keep("s", "a.mkv")
		p.n++
		k := must(p.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(p.n)}, owner))
		check(t, p.v.SetLayout(t.Context(), key, vault.Layout{Container: "raw", Members: []vault.Member{postedFile("a.mkv", 0), postedFile("b.mkv", 1<<20)}}))
		check(t, p.bind(k, key, "b.mkv", "s", proven))
		if r := p.row(k, "s"); r.State.Kind != Ready || r.NZB.Why != want || r.NZB.SeenAt.IsZero() == proven || r.NZB.Next.Sub(p.clock.db) != day {
			t.Errorf("proven %v: %s, %+v", proven, r.State, r.NZB)
		}
	}
}

// When a file was last found whole, on the providers that it counts as found on: only a look
// at every article says so, and the check before a title is bound to it is one.
func TestNZBFoundWhole(t *testing.T) {
	there, sample := NZBResult{Answer: NZBThere, Whole: true}, NZBResult{Answer: NZBThere}
	unsure, gone := NZBResult{Answer: NZBUnsure, Whole: true}, NZBResult{Answer: NZBGone, Whole: true, Article: &NZBArticle{ID: "x"}}
	p := newPosts(t)
	key, _ := p.keep("s", "a.mkv")
	bound := p.clock.db
	said := func(name, set string, want time.Time) {
		t.Helper()
		found := must(p.s.nzbChecks(t.Context(), nzbSelect))[0]
		if got := must(p.s.nzbCopies(t.Context(), []int64{found.Hold}, set))[found.Hold][found.Item].found; !got.Equal(want) {
			t.Errorf("%s, on %q: found whole at %v, want %v", name, set, got, want)
		}
	}
	look := func(set string, r NZBResult) time.Time {
		p.clock.db = p.clock.db.Add(time.Hour)
		p.look(key, "a.mkv", set, r)
		return p.clock.db
	}
	said("bound", "s", bound)
	said("bound", "o", time.Time{})
	look("s", sample)
	said("a sample", "s", bound)
	whole := look("s", there)
	said("all of it", "s", whole)
	look("s", unsure)
	said("no proof", "s", whole)
	look("o", unsure)
	said("no proof on others", "s", whole)
	look("o", sample)
	said("a sample on others", "o", time.Time{})
	whole = look("o", there)
	said("all of it on others", "o", whole)
	must(p.s.MissedArticle(t.Context(), key, nil, []string{"a.mkv"}))
	said("a play missed something", "o", time.Time{})
	whole = look("o", there)
	said("and it is there", "o", whole)
	look("o", gone)
	said("missing", "o", time.Time{})

	// One that was taken without proof was never found.
	p = newPosts(t)
	key, films := p.keep("s", "a.mkv")
	check(t, p.v.SetLayout(t.Context(), key, vault.Layout{Container: "raw", Members: []vault.Member{postedFile("b.mkv", 0)}}))
	check(t, p.bind(films[0], key, "b.mkv", "s", false))
	said("taken without proof", "s", time.Time{})
	p.look(key, "b.mkv", "s", sample)
	said("and a sample of it", "s", time.Time{})
	if n := p.row(films[0], "s").NZB; n.Why != NZBWhyUnproven {
		t.Errorf("a sample ends the doubt: %+v", n)
	}
	// Whatever comes between: the next look is at every article all the same.
	for _, between := range []NZBAnswer{NZBUnread, NZBSilent, NZBTroubled} {
		p.look(key, "b.mkv", "s", unsure)
		p.look(key, "b.mkv", "s", NZBResult{Answer: between})
		if c := must(p.s.nzbChecks(t.Context(), nzbSelect))[0]; !c.Doubtful() {
			t.Errorf("answer %d ends the doubt: %+v", between, c.State)
		}
		p.look(key, "b.mkv", "s", sample)
		said("a sample after that", "s", time.Time{})
	}
	p.clock.db = p.clock.db.Add(time.Hour)
	p.look(key, "b.mkv", "s", there)
	whole = p.clock.db
	said("all of it at last", "s", whole)
	if c := must(p.s.nzbChecks(t.Context(), nzbSelect))[0]; c.Doubtful() || c.State.Why != "" {
		t.Errorf("found whole: %+v", c.State)
	}
}

// Of one that is described otherwise than when a title got it, nobody takes the new
// description without proof. The title that proves it has it, and the look that follows at
// once is for all who have it, whichever was kept first.
func TestNZBDescribedOtherwise(t *testing.T) {
	for _, later := range []bool{true, false} {
		ctx, p := t.Context(), newPosts(t)
		title := func() Keep {
			p.n++
			return must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(p.n)}, owner))
		}
		first := title()
		key, films := p.keep("s", "a.mkv")
		second := title()
		if !later {
			first, second = second, first
		}
		barred := func(want bool) {
			t.Helper()
			if lost, here, err := p.s.LostNZB(ctx, key, "a.mkv", "s"); err != nil || lost != want || here {
				t.Errorf("kept later %v: lost %v, here %v, %v", later, lost, here, err)
			}
		}
		barred(false)
		p.describe(key, "a.mkv", 7)
		barred(true)
		if err := p.bind(second, key, "a.mkv", "s", false); !errors.Is(err, ErrStale) {
			t.Errorf("kept later %v: taken without proof: %v", later, err)
		}
		check(t, p.bind(second, key, "a.mkv", "s", true))
		p.state(films[0], "s", "not-held/unconfirmed")
		p.state(second, "s", "ready")
		c, _, ok := p.next("s")
		if !ok || c.Described || p.proof(key, "a.mkv").DescribedBy(c.Sum) {
			t.Fatalf("kept later %v: next %v: %+v", later, ok, c)
		}
		if !must(p.s.RecordChanged(ctx, key)) {
			t.Errorf("kept later %v: one of them has it as something else", later)
		}
		c, _, _ = p.next("s")
		check(t, p.s.WriteNZBCheck(ctx, c, "s", NZBResult{Answer: NZBThere, Whole: true, Proof: p.proof(key, "a.mkv")}, 1))
		for _, k := range []Keep{films[0], second} {
			p.state(k, "s", "ready")
		}
		if c, _, ok := p.next("s"); ok || must(p.s.RecordChanged(ctx, key)) {
			t.Errorf("kept later %v: looked at again: %+v", later, c)
		}
		barred(false)
		check(t, p.bind(first, key, "a.mkv", "s", false))
	}
}

// Whatever the NZB says otherwise of a file, its size too, the file is what it says today,
// for all titles that have it: a look asks for that one, and what it proves is written for
// all of them, also for one that was bound to it before.
func TestNZBSaysAnotherSize(t *testing.T) {
	const size = 2 << 20
	was := postedFile("a.mkv", 0)
	bigger, elsewhere, both := was, postedFile("a.mkv", 7), was
	bigger.Size, both.Size, both.Extents = size, size, []vault.Extent{{Offset: 7, Size: size}}
	for name, now := range map[string]vault.Member{"the size": bigger, "the description": elsewhere, "both": both} {
		for _, later := range []bool{false, true} { // the second title has the file as it is now
			for _, answer := range []NZBAnswer{NZBThere, NZBUnsure, NZBGone} {
				t.Run(fmt.Sprintf("%s, later %v, answer %d", name, later, answer), func(t *testing.T) {
					ctx, p := t.Context(), newPosts(t)
					key, films := p.keep("s", "a.mkv")
					p.n++
					films = append(films, must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(p.n)}, owner)))
					if !later {
						check(t, p.bind(films[1], key, "a.mkv", "s", true))
					}
					check(t, p.v.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{now}}))
					if later {
						check(t, p.bind(films[1], key, "a.mkv", "s", true))
					}
					is := func(when string, sizes [2]int64, want ...string) {
						t.Helper()
						for i, k := range films {
							p.state(k, "s", want[i])
							if got := p.row(k, "s").FileSize; got != sizes[i] {
								t.Errorf("%s: title %d has %d bytes, want %d", when, i, got, sizes[i])
							}
						}
					}
					look := func(answer NZBAnswer) {
						t.Helper()
						c, _, ok := p.next("s")
						if !ok || c.Described {
							must(p.s.RecordChanged(ctx, key))
							if c, _, ok = p.next("s"); !ok || c.Described {
								t.Fatalf("next %v: %+v", ok, c)
							}
						}
						check(t, p.s.WriteNZBCheck(ctx, c, "s", NZBResult{Answer: answer, Whole: true, Proof: p.proof(key, "a.mkv")}, 1))
					}
					before, second := [2]int64{was.Size, was.Size}, "not-held/unconfirmed"
					if later {
						before[1], second = now.Size, "ready"
					}
					is("changed", before, "not-held/unconfirmed", second)
					look(answer)
					switch answer {
					case NZBUnsure:
						is("no proof", before, "not-held/unconfirmed", second)
					case NZBGone:
						is("missing", before, "not-held/unconfirmed", "not-held/unconfirmed")
						p.clock.db = p.clock.db.Add(nzbMissAgain)
						look(answer)
						is("missing again", before, "needs-you/gone-from-account", "needs-you/gone-from-account")
					}
					if answer != NZBThere {
						p.clock.db = p.clock.db.Add(nzbLostAgain)
						look(NZBThere)
					}
					is("found", [2]int64{now.Size, now.Size}, "ready", "ready")
					if lost, _, err := p.s.LostNZB(ctx, key, "a.mkv", "s"); err != nil || lost || must(p.s.RecordChanged(ctx, key)) {
						t.Errorf("lost %v, %v, or still described otherwise", lost, err)
					}
				})
			}
		}
	}
}

// A new size is a change of the copy, a new description alone is none. The mark of a
// renumbered title and the work that is under way, whatever it is, are still about it.
func TestNZBOfAnotherSizeIsARevision(t *testing.T) {
	was := postedFile("a.mkv", 0)
	bigger, elsewhere := was, postedFile("a.mkv", 7)
	bigger.Size = 2 << 20
	for name, now := range map[string]vault.Member{"the size": bigger, "the description": elsewhere} {
		t.Run(name, func(t *testing.T) {
			ctx, p := t.Context(), newPosts(t)
			key, films := p.keep("s", "a.mkv")
			p.n++
			films = append(films, must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(p.n)}, owner)))
			check(t, p.v.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{now}}))
			check(t, p.bind(films[1], key, "a.mkv", "s", true)) // as it is now
			var jobs []Job
			var before []int64
			for _, k := range films {
				j := must(p.s.AddJob(ctx, Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobRetry, Batch: "b"}))
				must(p.db.ExecContext(ctx, `UPDATE keep_jobs SET status='running',owner_node='n',lease_until=? WHERE id=?`, ms(p.clock.db.Add(time.Hour)), j.ID))
				jobs, before = append(jobs, must(p.s.Job(ctx, j.ID))), append(before, must(p.s.Bindings(ctx, k.ID))[0].Revision)
			}
			must(p.db.ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=revision`))
			for _, when := range []string{"proven", "proven again"} {
				must(p.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=1`))
				c, _, ok := p.next("s")
				if !ok {
					t.Fatal(when, "nothing to look at")
				}
				check(t, p.s.WriteNZBCheck(ctx, c, "s", NZBResult{Answer: NZBThere, Whole: true, Proof: p.proof(key, "a.mkv")}, 1))
				for i, k := range films {
					want := before[i]
					if i == 0 && now.Size != was.Size {
						want++
					}
					if b := must(p.s.Bindings(ctx, k.ID))[0]; b.Revision != want || b.FileSize != now.Size {
						t.Errorf("%s: title %d has revision %d and %d bytes, want %d and %d", when, i, b.Revision, b.FileSize, want, now.Size)
					}
				}
			}
			var marked int
			check(t, p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_bindings WHERE renumbered_revision=revision`).Scan(&marked))
			if marked != len(films) {
				t.Errorf("%d marked", marked)
			}
			must(p.db.ExecContext(ctx, `UPDATE keep_bindings SET renumbered_revision=NULL`))
			for i, j := range jobs {
				if err := p.s.CheckLease(ctx, j); err != nil {
					t.Errorf("the work for title %d: %v", i, err)
				}
			}
		})
	}
}

// A file that has several routes is what the one on the present providers says, else the
// newest, whoever reads it, and has that one alone after the next check.
func TestNZBOneRoute(t *testing.T) {
	for _, on := range []string{"s", "o"} {
		ctx, p := t.Context(), newPosts(t)
		key, films := p.keep("s", "a.mkv")
		there := NZBResult{Answer: NZBThere, Whole: true}
		if on != "s" {
			p.look(key, "a.mkv", on, there)
		}
		p.routes(on, "a", "z")
		if lost, _, err := p.s.LostNZB(ctx, key, "a.mkv", "s"); err != nil || lost {
			t.Errorf("on %q: lost %v, %v", on, lost, err)
		}
		p.state(films[0], on, "ready")
		if n := p.row(films[0], "s").NZB; n.Moved != (on == "o") {
			t.Errorf("on %q: %+v", on, n)
		}
		must(p.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=1`))
		c, _, ok := p.next("s")
		if !ok || c.Set != on || c.Status != RoutePresent {
			t.Fatalf("on %q: next %v: %+v", on, ok, c)
		}
		check(t, p.s.WriteNZBCheck(ctx, c, "s", there, 1))
		p.state(films[0], "s", "ready")
		if left := must(p.s.nzbChecks(ctx, nzbRoutes)); len(left) != 1 || left[0].Set != "s" {
			t.Errorf("on %q: %+v", on, left)
		}
	}
}

func TestNextNZBLook(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct{ age, want time.Duration }{{time.Hour, day}, {-time.Hour, day}, {5 * day, 5 * day}, {400 * day, 30 * day}} {
		if got := NextNZBLook(testEpoch, testEpoch.Add(-tc.age), 1).Sub(testEpoch); got != tc.want {
			t.Errorf("posted %v ago: %v, want %v", tc.age, got, tc.want)
		}
	}
	if got := NextNZBLook(testEpoch, time.Time{}, 0.9).Sub(testEpoch); got != 27*day {
		t.Error("no date:", got)
	}
}

// posts is a store with kept NZBs.
type posts struct {
	t     *testing.T
	s     *Store
	db    *sql.DB
	v     vault.Store
	clock *testClock
	n     int64
}

func newPosts(t *testing.T) *posts {
	s, db, clock := newTestStore(t)
	must(db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
	return &posts{t: t, s: s, db: db, clock: clock, v: must(vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: db, NeededFiles: s.NZBFiles}))}
}

func postedFile(name string, at int64) vault.Member {
	return vault.Member{Name: name, Size: 1 << 20, Stored: true, Extents: []vault.Extent{{Offset: at, Size: 1 << 20}}}
}

// keep keeps a film for each file of one NZB, checked on set now.
func (p *posts) keep(set string, files ...string) (key vault.Key, films []Keep) {
	p.t.Helper()
	ctx := p.t.Context()
	p.n++
	raw := fmt.Sprintf(`<nzb><file subject="post" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">a%d@x</segment></segments></file></nzb>`, p.n)
	key = must(p.v.Put(ctx, vault.PutRequest{Release: core.Release{ID: fmt.Sprint("r", p.n), IndexerID: "news"}, NZB: []byte(raw)}))
	l := vault.Layout{Container: "raw"}
	for i, name := range files {
		l.Members = append(l.Members, postedFile(name, int64(i)<<20))
	}
	check(p.t, p.v.SetLayout(ctx, key, l))
	for _, name := range files {
		p.n++
		k := must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(p.n)}, owner))
		films = append(films, k)
		p.publish(k, key, name, set)
	}
	return key, films
}

func (p *posts) publish(k Keep, key vault.Key, file, set string) {
	p.t.Helper()
	check(p.t, p.bind(k, key, file, set, true))
}

// describe has the stored NZB say that the file begins elsewhere.
func (p *posts) describe(key vault.Key, file string, at int64) {
	p.t.Helper()
	check(p.t, p.v.SetLayout(p.t.Context(), key, vault.Layout{Container: "raw", Members: []vault.Member{postedFile(file, at)}}))
}

// size is that of the file as the stored NZB has it now.
func (p *posts) size(key vault.Key, file string) int64 {
	p.t.Helper()
	of := must(p.v.Get(p.t.Context(), key)).Layout.Members
	return of[slices.IndexFunc(of, func(m vault.Member) bool { return m.Name == file })].Size
}

// proof is the file as the stored NZB describes it now.
func (p *posts) proof(key vault.Key, file string) *Binding {
	p.t.Helper()
	b := &Binding{FilePath: file, FileSize: p.size(key, file)}
	if !b.Verify(p.t.Context(), p.v, key) {
		p.t.Fatal("not covered")
	}
	return b
}

// routes gives the file with a route on one set older ones on others, where it was lost.
func (p *posts) routes(on string, others ...string) {
	p.t.Helper()
	for i, set := range others {
		must(p.db.ExecContext(p.t.Context(), `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at,next_due,checked_set,checked_at,check_state)
 SELECT hold_id,provider_id,CAST(? AS TEXT),item_id,selection,origin,'gone',seen_at,updated_at-?,next_due,CAST(? AS TEXT),checked_at-?,check_state FROM keep_routes WHERE account_fp=?`, set, i+1, set, i+1, on))
	}
}

// bind binds k to a file after a check of every article on set, which found it or could not
// prove it.
func (p *posts) bind(k Keep, key vault.Key, file, set string, proven bool) error {
	p.t.Helper()
	ctx := p.t.Context()
	j := must(p.s.AddJob(ctx, Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobAdd}))
	b := Binding{FilePath: file, FileSize: p.size(key, file), BoundBy: BoundByMatch, Unproven: !proven}
	if !b.Verify(ctx, p.v, key) {
		p.t.Fatal("not covered")
	}
	r := Route{ProviderID: UsenetProvider, AccountFP: set, ItemID: NZBItem(file), Origin: OriginServed, Status: RoutePresent, Selection: Selection{Paths: []string{file}}, CheckedAt: p.clock.db, CheckAgain: p.clock.db.Add(24 * time.Hour)}
	if proven {
		r.SeenAt = p.clock.db
	}
	err := p.s.Publish(ctx, j, Hold{ReleaseID: string(key), Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key)}, r, b)
	must(p.db.ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL WHERE id=?`, j.ID))
	return err
}

func (p *posts) next(set string) (NZBCheck, time.Duration, bool) {
	p.t.Helper()
	c, wait, ok, err := p.s.NextNZBCheck(p.t.Context(), set)
	check(p.t, err)
	return c, wait, ok
}

func (p *posts) row(k Keep, set string) TitleRow {
	p.t.Helper()
	configured := map[string]string{UsenetProvider: set}
	if set == "" {
		configured = map[string]string{}
	}
	page := Page{}
	check(p.t, p.s.readKeeps(p.t.Context(), &page, []int64{k.ID}, Evidence{Configured: configured}))
	return page.Keeps[0].Rows[0]
}

func (p *posts) state(k Keep, set, want string) {
	p.t.Helper()
	if got := p.row(k, set); got.State.String() != want {
		p.t.Errorf("on %q: %s, want %s (%+v)", set, got.State, want, got.NZB)
	}
}

// Which file is next, what is written down and what the title is then.
func TestNZBChecksOfAPack(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	gone := NZBResult{Answer: NZBGone, Whole: true, Article: &NZBArticle{Part: 1}}
	key, films := p.keep("s", "a.mkv", "b.mkv")
	_, single := p.keep("s", "c.mkv")
	if _, wait, ok := p.next("s"); ok || wait != 24*time.Hour {
		t.Fatal("just checked:", wait, ok)
	}
	p.state(films[0], "s", "ready")
	p.state(films[0], "", "not-held/looking") // as with an account that is not configured any more

	// Another set of providers: nobody has asked it, and nothing was written for that.
	p.state(films[0], "o", "not-held/unconfirmed")
	if n := p.row(films[0], "o").NZB; !n.Moved || !n.SeenAt.IsZero() || n.Why != NZBWhyProviders || !n.Next.IsZero() {
		t.Fatalf("%+v", n)
	}
	for i := range 3 {
		c, _, ok := p.next("o")
		if !ok || c.Asked != "s" {
			t.Fatal(i, ok, c)
		}
		answer := NZBResult{Answer: NZBThere}
		if c.File == "b.mkv" {
			answer.Answer = NZBSilent
		}
		check(t, p.s.WriteNZBCheck(ctx, c, "o", answer, 1))
		if err := p.s.WriteNZBCheck(ctx, c, "o", answer, 1); !errors.Is(err, ErrStale) {
			t.Fatal("written twice:", err)
		}
	}
	if _, wait, ok := p.next("o"); ok || wait != 30*time.Minute {
		t.Fatal("asked of all:", wait, ok)
	}
	p.state(films[0], "o", "ready")
	p.state(films[1], "o", "not-held/unconfirmed")
	p.state(films[1], "s", "ready") // the old set is back

	// An article of the first file is missing. The second one is its own.
	p.clock.db = p.clock.db.Add(30 * time.Minute)
	c, _, _ := p.next("o")
	check(t, p.s.WriteNZBCheck(ctx, c, "o", NZBResult{Answer: NZBThere}, 1))
	some, err := p.s.MissedArticle(ctx, key, &NZBArticle{File: 3, Part: 4, ID: "m"}, []string{"a.mkv"})
	if check(t, err); !some {
		t.Fatal("not noted")
	}
	p.state(films[0], "o", "ready") // a play alone decides nothing
	c, _, ok := p.next("o")
	if !ok || c.File != "a.mkv" || !c.State.Whole || *c.State.Article != (NZBArticle{File: 3, Part: 4, ID: "m"}) {
		t.Fatalf("%+v", c)
	}
	control := must(p.s.NZBControl(ctx, c, "o", 5))
	if len(control) != 1 || control[0].File != "c.mkv" {
		t.Fatalf("control: %+v", control)
	}
	missing := gone
	missing.Missing = control
	check(t, p.s.WriteNZBCheck(ctx, c, "o", missing, 1))
	p.state(films[0], "o", "not-held/unconfirmed")
	p.state(films[1], "o", "ready")
	if n := p.row(films[0], "o").NZB; n.Moved || n.Why != NZBWhyMissing || n.Next.Sub(p.clock.db) != time.Hour {
		t.Fatalf("%+v", n)
	}
	if c, _, ok = p.next("o"); !ok || c.File != "c.mkv" || c.State.Whole {
		t.Fatalf("the control that missed one is not looked at in its turn: %+v", c)
	}
	check(t, p.s.WriteNZBCheck(ctx, c, "o", NZBResult{Answer: NZBSilent}, 1))
	if got := must(p.s.NZBControl(ctx, c, "o", 5)); len(got) != 1 || got[0].File != "b.mkv" {
		t.Fatalf("a control nobody answered for: %+v", got)
	}
	p.clock.db = p.clock.db.Add(time.Hour)
	for range 2 {
		c, _, _ = p.next("o")
		if c.File == "a.mkv" && !c.Second("o") {
			t.Fatal("not the second look")
		}
		check(t, p.s.WriteNZBCheck(ctx, c, "o", gone, 1))
	}
	if r := p.row(films[0], "o"); r.NZB.Next.Sub(p.clock.db) != 7*24*time.Hour {
		t.Fatalf("%+v", r.NZB)
	}
	p.state(films[0], "o", "needs-you/gone-from-account")
	p.state(single[0], "o", "not-held/unconfirmed")

	// Let go, the first file has no date any more, while the second still has.
	check(t, func() error { _, err := p.s.RemoveReason(ctx, films[0].ID, owner); return err }())
	left := ""
	check(t, p.s.each(ctx, `SELECT selection FROM keep_routes WHERE next_due IS NOT NULL`, func(rows *sql.Rows) error {
		var s string
		err := rows.Scan(&s)
		left += s
		return err
	}))
	if strings.Contains(left, "a.mkv") || !strings.Contains(left, "b.mkv") {
		t.Fatal(left)
	}
	// Bound again on another set, a file has one route.
	k := must(p.s.Add(ctx, Keep{TitleKey: films[0].TitleKey}, owner))
	p.publish(k, key, "a.mkv", "new")
	var n int
	check(t, p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_routes WHERE item_id=?`, NZBItem("a.mkv")).Scan(&n))
	if p.state(k, "new", "ready"); n != 1 {
		t.Fatal(n, "routes")
	}
}

// A title is bound to a file again while that is taken off the schedule: it stays on.
func TestNZBBoundWhileItEnds(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	if store.DialectOf(p.db) != store.Postgres {
		t.Skip("one writer at a time")
	}
	_, films := p.keep("s", "a.mkv")
	bind := func(db interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}, file string) {
		must(db.ExecContext(ctx, `UPDATE keep_bindings SET file_path=? WHERE keep_id=?`, file, films[0].ID))
	}
	bind(p.db, "other.mkv")
	p.clock.db = p.clock.db.Add(48 * time.Hour)
	var hold int64
	check(t, p.db.QueryRowContext(ctx, `SELECT hold_id FROM keep_bindings WHERE keep_id=?`, films[0].ID).Scan(&hold))
	var got NZBCheck
	blocker, done := blockedWriter(t, p.db, `SELECT id FROM keep_holds WHERE id=? FOR UPDATE`, hold, func(ctx context.Context, tx *sql.Tx) (err error) {
		got, _, _, err = p.s.WithTx(tx).NextNZBCheck(ctx, "s")
		return err
	})
	bind(blocker, "a.mkv")
	check(t, blocker.Commit())
	check(t, <-done)
	if got.File != "a.mkv" {
		t.Fatalf("looks at %q", got.File)
	}
}

// The stored NZB describes the file otherwise, or is marked as dead: the file is
// looked at, and what was checked is written down as what it is now.
func TestNZBRecordChanged(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	key, films := p.keep("s", "a.mkv", "b.mkv")
	changed := func(want bool) {
		t.Helper()
		if some := must(p.s.RecordChanged(ctx, key)); some != want {
			t.Fatal("looked at:", some)
		}
	}
	changed(false)
	if some := must(p.s.RecordChanged(ctx, "nzb:nobody")); some {
		t.Fatal("somebody else's")
	}
	hs := p.v.(vault.HealthScope)
	hs.SetProviderScope("scope")
	check(t, vault.MarkPlaybackMissing(ctx, p.v, key, "scope", false))
	changed(false) // the play said which article
	p.state(films[0], "s", "ready")
	must(p.db.ExecContext(ctx, `UPDATE vault_releases SET health=?,outcome_scope='scope',health_at=? WHERE key=?`, vault.HealthDead, testEpoch.Unix()+1, key))
	changed(true)
	p.state(films[0], "s", "ready")
	for range 2 {
		c, _, ok := p.next("s")
		if !ok || c.State.Whole || !c.Described {
			t.Fatalf("%+v", c)
		}
		p.clock.db = testEpoch.Add(2 * time.Second)
		check(t, p.s.WriteNZBCheck(ctx, c, "s", NZBResult{Answer: NZBThere}, 1))
	}
	changed(false)

	check(t, p.v.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{postedFile("a.mkv", 7), postedFile("b.mkv", 1<<20)}}))
	p.state(films[0], "s", "not-held/unconfirmed")
	if n := p.row(films[0], "s").NZB; n.Why != NZBWhyChanged {
		t.Errorf("%+v", n)
	}
	p.state(films[1], "s", "ready")
	changed(true)
	c, _, ok := p.next("s")
	if !ok || c.File != "a.mkv" || c.Described {
		t.Fatalf("%+v", c)
	}
	proof := Binding{FilePath: c.File, FileSize: p.size(key, c.File)}
	if !proof.Verify(ctx, p.v, key) {
		t.Fatal("not covered")
	}
	// Written anew once more during the check, it proves nothing.
	l := vault.Layout{Container: "raw", Members: []vault.Member{postedFile("a.mkv", 9), postedFile("b.mkv", 1<<20)}}
	check(t, p.v.SetLayout(ctx, key, l))
	good := NZBResult{Answer: NZBThere, Whole: true, Proof: &proof}
	if err := p.s.WriteNZBCheck(ctx, c, "s", good, 1); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if !proof.Verify(ctx, p.v, key) {
		t.Fatal("not covered")
	}
	check(t, p.s.WriteNZBCheck(ctx, c, "s", good, 1))
	p.state(films[0], "s", "ready")
	changed(false)

	// Neither a pin on another release nor what became of the record since changes why.
	must(p.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'another','{}',1)`, int64(films[0].TitleKey)))
	if r := p.row(films[0], "s"); r.PinMet || r.NZB.Why != "" || r.State.Kind == Ready || r.State.Detail == Unconfirmed {
		t.Errorf("a strict pin on another: %s, %+v", r.State, r.NZB)
	}
	must(p.db.ExecContext(ctx, `DELETE FROM resolver_pins`))
	must(p.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone' WHERE item_id=?`, NZBItem("a.mkv")))
	check(t, p.v.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{postedFile("a.mkv", 5), postedFile("b.mkv", 1<<20)}}))
	if r := p.row(films[0], "s"); r.NZB.Why != "" || r.State.Detail == Unconfirmed {
		t.Errorf("lost: %s, %+v", r.State, r.NZB)
	}
}

// Among many copies each question goes by its own index, and the accounts' never
// meets a file of an NZB.
func TestNZBCheckPlans(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	p.keep("s", "a.mkv")
	must(p.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<8000)
 INSERT INTO keep_holds(id,release_id,protocol,content_key,vault_key,name,created_at) SELECT i,'old','usenet','nzb:'||CAST(i AS TEXT),'nzb:'||CAST(i AS TEXT),'old',1 FROM n`))
	must(p.db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,status,origin,updated_at,next_due,checked_set,checked_at,seen_at)
 SELECT id,CASE WHEN id%2=0 THEN ' usenet' ELSE 'p' END,'s','old','present','served',1,CASE WHEN id%2=0 THEN 5 ELSE 5000 END+id,'s',id,id FROM keep_holds WHERE id>1`))
	must(p.db.ExecContext(ctx, "ANALYZE keep_routes"))
	must(p.db.ExecContext(ctx, "ANALYZE keep_holds"))
	for _, q := range []planRow{
		{"accounts", "keep_routes_read", earliestAccountSQL, nil},
		{"below", "keep_routes_nzb_set", nzbUnaskedBelow, []any{"s"}},
		{"above", "keep_routes_nzb_set", nzbUnaskedAbove, []any{"s"}},
		{"urgent", "keep_routes_nzb_rank", nzbInLine, []any{nzbUrgent, 7}},
		{"in line", "keep_routes_nzb_rank", nzbInLine, []any{nzbUsual, 7}},
		{"new", "keep_routes_nzb_rank", nzbInLine, []any{nzbNew, 7}},
		{"next", "keep_routes_nzb_rank", nzbNextInLine, []any{nzbUsual}},
		{"control", "keep_routes_nzb_set", nzbGoodOnes, []any{"s", 1, 80}},
		{"control, not found", "keep_routes_nzb_set", nzbBadOnes, []any{"s", 1, 80}},
		{"control, below", "keep_routes_nzb_set", nzbOldBelow, []any{"s", 1, 80}},
		{"control, above", "keep_routes_nzb_set", nzbOldAbove, []any{"s", 1, 80}},
	} {
		if plan := explain(t, p.db, q.query, q.args); !strings.Contains(plan, q.index) || strings.Contains(plan, "TEMP B-TREE FOR ORDER") {
			t.Errorf("%s: %s", q.name, plan)
		}
	}
	at, provider, _, _, err := p.s.NextAccountRead(ctx)
	if check(t, err); provider != "p" || at.UnixMilli() != 5003 {
		t.Error("the account to read:", provider, at)
	}
	for _, m := range store.MigrationScripts(map[string]int{"keep": 3}) {
		if m.Component == "keep" && m.Version == nzbCheckStep+1 && (!m.IndexOnly || len(m.Postgres) != 0) {
			t.Error("not after listening")
		}
	}
}

// torrentHold is the hold of a torrent.
func (s *Store) torrentHold(ctx context.Context, hash string) (Hold, error) {
	return s.holdOf(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hash})
}

// foundNZB is a file of a stored NZB as an import finds it: nobody has asked for it.
func (p *posts) foundNZB(key vault.Key, file string, title core.RatingKey) ImportBinding {
	p.t.Helper()
	b := Binding{FilePath: file, FileSize: 1 << 20, BoundBy: BoundByMatch}
	if !b.Verify(p.t.Context(), p.v, key) {
		p.t.Fatal("not covered")
	}
	r := Route{ProviderID: UsenetProvider, AccountFP: NZBUnasked, ItemID: NZBItem(file), Selection: Selection{Paths: []string{file}}}
	return ImportBinding{Hold: Hold{ReleaseID: string(key), Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key), Name: "n"},
		Routes: []Route{r}, Fills: []Fill{{Vacancy: Vacancy{TitleKey: title}, Route: r, Binding: b}}, Check: fine}
}

// store has an NZB with these files that nobody is bound to.
func (p *posts) store(files ...string) vault.Key {
	p.t.Helper()
	key, films := p.keep("s", files...)
	for _, k := range films {
		must(p.s.RemoveReason(p.t.Context(), k.ID, owner))
	}
	must(p.db.ExecContext(p.t.Context(), `DELETE FROM keep_routes`))
	must(p.db.ExecContext(p.t.Context(), `DELETE FROM keep_losses`))
	return key
}

func (p *posts) bindFound(b ImportBinding, k Keep) ([]int64, error) {
	p.t.Helper()
	return (&readyWorld{t: p.t, s: p.s, db: p.db}).bindFound(b, k.ID)
}

// A title can get a file of an NZB that nobody has asked for yet. It is not Ready then, plays,
// and is asked for, every article of it, when nothing else is due. What that finds decides: it is
// Ready, or a lost copy like any other, and if nobody can tell it stays as it is.
func TestBindFoundNZB(t *testing.T) {
	gone := NZBResult{Answer: NZBGone, Whole: true, Article: &NZBArticle{Part: 1}}
	for _, tc := range []struct {
		name   string
		looks  []NZBResult
		state  string
		why    string
		losses string
	}{
		{"it is there", []NZBResult{{Answer: NZBThere, Whole: true}}, "ready", "", ""},
		{"nobody answers", []NZBResult{{}}, "not-held/unconfirmed", NZBWhySilent, ""},
		{"nobody answers at first", []NZBResult{{}, {Answer: NZBThere, Whole: true}}, "ready", "", ""},
		{"it cannot be proven", []NZBResult{{Answer: NZBUnsure, Whole: true}}, "not-held/unconfirmed", NZBWhyUnasked, ""},
		{"it cannot be proven at first", []NZBResult{{Answer: NZBUnsure, Whole: true}, {Answer: NZBThere, Whole: true}}, "ready", "", ""},
		{"an article is missing", []NZBResult{gone}, "not-held/unconfirmed", NZBWhyMissing, ""},
		{"it is gone", []NZBResult{gone, gone}, "needs-you/gone-from-account", NZBWhyMissing, " articles due"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, p := t.Context(), newPosts(t)
			key := p.store("a.mkv")
			p.keep("s", "other.mkv")
			k := must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(70)}, owner))
			if bound := must(p.bindFound(p.foundNZB(key, "a.mkv", k.TitleKey), k)); len(bound) != 1 {
				t.Fatal("bound", bound)
			}
			p.state(k, "s", "not-held/unconfirmed")
			row := p.row(k, "s")
			if n := row.NZB; n.Why != NZBWhyUnasked || !n.CheckedAt.IsZero() || !n.SeenAt.IsZero() || !row.Plays() {
				t.Errorf("%+v", n)
			}
			if jobs := must(p.s.Jobs(ctx, k.ID)); len(jobs) != 0 {
				t.Errorf("jobs %+v", jobs)
			}
			for _, e := range historyOf(t, p.s, k.TitleKey) {
				if e.Event == EventTied && (e.Account != "" || e.Service != UsenetProtocol) {
					t.Errorf("%+v", e)
				}
			}
			for _, r := range tc.looks {
				c, _, ok := p.next("s")
				if !ok || c.File != "a.mkv" || !c.State.Whole {
					t.Fatalf("next is %+v", c)
				}
				check(t, p.s.WriteNZBCheck(ctx, c, "s", r, 1))
				p.clock.db = p.clock.db.Add(time.Hour)
			}
			if tc.losses != "" {
				tc.losses = fmt.Sprint(k.ID) + tc.losses
			}
			if got := losses(t, p.s); got != tc.losses {
				t.Errorf("losses %q, want %q", got, tc.losses)
			}
			p.state(k, "s", tc.state)
			if n := p.row(k, "s").NZB; n.Why != tc.why {
				t.Errorf("%+v", n)
			}
		})
	}
}

// What an import brought waits for all that has a date, or was found on other providers, and
// for a second look; but one that a play missed something of does not.
func TestUnaskedNZBsComeLast(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	key := p.store("new.mkv", "played.mkv")
	for n, file := range []string{"new.mkv", "played.mkv"} {
		k := must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(70 + n))}, owner))
		must(p.bindFound(p.foundNZB(key, file, k.TitleKey), k))
	}
	p.keep("s", "due.mkv", "missed.mkv", "moved.mkv")
	set := func(file, what string, args ...any) {
		must(p.db.ExecContext(ctx, `UPDATE keep_routes SET `+what+` WHERE item_id=?`, append(args, NZBItem(file))...))
	}
	now := ms(p.clock.db)
	set("played.mkv", `check_state='{"whole":true,"article":{"file":0,"part":1,"id":"x"}}',check_rank=?,next_due=?`, nzbUrgent, now)
	set("due.mkv", `next_due=?`, now-5000)
	set("missed.mkv", `next_due=?,check_rank=?,first_miss_at=?`, now-1, nzbUrgent, now-1000)
	set("moved.mkv", `checked_set='o',account_fp='o'`)
	var got []string
	for range 5 {
		c, _, ok := p.next("s")
		if !ok {
			break
		}
		got = append(got, c.File)
		set(c.File, `next_due=?,checked_set='s',account_fp=CASE WHEN account_fp='o' THEN 's' ELSE account_fp END`, now+5000)
	}
	if want := []string{"missed.mkv", "played.mkv", "moved.mkv", "due.mkv", "new.mkv"}; !slices.Equal(got, want) {
		t.Errorf("in turn %v, want %v", got, want)
	}
}

// What is urgent goes before every older file that is new: whatever a play missed, also if it
// cannot say which article, a changed record, and a second look, until somebody has answered.
func TestUrgentNZBsGoFirst(t *testing.T) {
	ctx := t.Context()
	for name, event := range map[string]func(p *posts, key vault.Key){
		"a play that cannot say which article": func(p *posts, key vault.Key) {
			if !must(p.s.MissedArticle(ctx, key, nil, []string{"z.mkv"})) {
				t.Error("nothing of it")
			}
		},
		"the post is marked as dead": func(p *posts, key vault.Key) {
			p.v.(vault.HealthScope).SetProviderScope("s")
			must(p.db.ExecContext(ctx, `UPDATE vault_releases SET health=?,outcome_scope='s',health_at=? WHERE key=?`, vault.HealthDead, p.clock.db.Unix()+1, key))
			if !must(p.s.RecordChanged(ctx, key)) {
				t.Error("nothing of it")
			}
		},
		"a play with one": func(p *posts, key vault.Key) {
			if !must(p.s.MissedArticle(ctx, key, &NZBArticle{File: 3, Part: 4, ID: "m"}, []string{"z.mkv"})) {
				t.Error("nothing of it")
			}
		},
		"its record changed": func(p *posts, key vault.Key) {
			check(t, p.v.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{postedFile("z.mkv", 7)}}))
			if !must(p.s.RecordChanged(ctx, key)) {
				t.Error("nothing of it")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPosts(t)
			keys := []vault.Key{p.store("a.mkv"), p.store("z.mkv")}
			for n, file := range []string{"a.mkv", "z.mkv"} {
				key := keys[n]
				k := must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(70 + n))}, owner))
				must(p.bindFound(p.foundNZB(key, file, k.TitleKey), k))
				if p.clock.db = p.clock.db.Add(time.Second); n == 1 {
					event(p, key)
				}
			}
			for turn, r := range []NZBResult{{}, {Answer: NZBGone, Whole: true, Article: &NZBArticle{Part: 1}}, {Answer: NZBGone, Whole: true, Article: &NZBArticle{Part: 1}}} {
				c, _, ok := p.next("s")
				if !ok || c.File != "z.mkv" {
					t.Fatalf("turn %d: %q", turn, c.File)
				}
				check(t, p.s.WriteNZBCheck(ctx, c, "s", r, 1))
				p.clock.db = p.clock.db.Add(2 * time.Hour)
			}
			if c, _, _ := p.next("s"); c.File != "a.mkv" {
				t.Errorf("then %q", c.File)
			}
		})
	}
}

// Choosing the next file costs the same however many are new: the first row of an index each time.
func TestNextNZBCheckAmongMany(t *testing.T) {
	ctx := t.Context()
	for _, many := range []int{600, 6000} {
		p := newPosts(t)
		p.keep("s", "a.mkv")
		must(p.db.ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO keep_holds(id,release_id,protocol,content_key,vault_key,name,created_at) SELECT i,'old','usenet','nzb:'||CAST(i AS TEXT),'nzb:'||CAST(i AS TEXT),'old',1 FROM n`, many))
		must(p.db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,status,origin,updated_at,next_due,checked_set,checked_at,check_rank,check_state)
 SELECT id,' usenet',?,'new','present','served',1,id,?,0,?,'{"whole":true}' FROM keep_holds WHERE id>1`, NZBUnasked, NZBUnasked, nzbNew))
		must(p.db.ExecContext(ctx, "ANALYZE keep_routes"))
		began := time.Now()
		for range 50 {
			for _, q := range []struct {
				query string
				args  []any
				want  int
			}{{nzbInLine, []any{nzbUrgent, 1 << 40}, 0}, {nzbUnaskedBelow, []any{"s"}, 0}, {nzbUnaskedAbove, []any{"s"}, 0}, {nzbInLine, []any{nzbNew, 1 << 40}, 1}} {
				if found := must(p.s.nzbChecks(ctx, q.query, q.args...)); len(found) != q.want {
					t.Fatalf("%d, %d found", many, len(found))
				}
			}
		}
		t.Logf("%d new files: %s a choice", many, time.Since(began)/50)
		for _, q := range []planRow{{"urgent", "keep_routes_nzb_rank", nzbInLine, []any{nzbUrgent, 7}}, {"new", "keep_routes_nzb_rank", nzbInLine, []any{nzbNew, 7}},
			{"below", "keep_routes_nzb_set", nzbUnaskedBelow, []any{"s"}}, {"above", "keep_routes_nzb_set", nzbUnaskedAbove, []any{"s"}}} {
			if plan := explain(t, p.db, q.query, q.args); !strings.Contains(plan, q.index) || strings.Contains(plan, "TEMP B-TREE FOR ORDER") {
				t.Errorf("%d, %s: %s", many, q.name, plan)
			}
		}
	}
}

// A copy that is still to be checked is one for every search that no person began for just that
// title, also without providers. The version beside it that has none is searched for.
func TestAnUnsureCopyIsNoMissingOne(t *testing.T) {
	article := &NZBArticle{Part: 1}
	for name, tc := range map[string]struct {
		looks []NZBResult
		lost  bool
	}{
		"nobody answers":      {looks: []NZBResult{{}}},
		"it cannot be proven": {looks: []NZBResult{{Answer: NZBUnsure, Whole: true}}},
		"it cannot be read":   {looks: []NZBResult{{Answer: NZBUnread}}},
		"trouble":             {looks: []NZBResult{{Answer: NZBTroubled, Article: article}}},
		"missed once":         {looks: []NZBResult{{Answer: NZBGone, Whole: true, Article: article}}},
		"lost":                {looks: []NZBResult{{Answer: NZBGone, Whole: true, Article: article}, {Answer: NZBGone, Whole: true, Article: article}}, lost: true},
	} {
		ctx, p := t.Context(), newPosts(t)
		set := "s"
		p.lossesOf(&set)
		key := p.store("a.mkv")
		k := must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(70)}, owner))
		must(p.bindFound(p.foundNZB(key, "a.mkv", k.TitleKey), k))
		for _, r := range tc.looks {
			c, _, ok := p.next(set)
			if !ok {
				t.Fatal("nothing to look at")
			}
			check(t, p.s.WriteNZBCheck(ctx, c, set, r, 1))
			p.clock.db = p.clock.db.Add(time.Hour)
		}
		svc := (&readyWorld{t: t, s: p.s, db: p.db}).upgrades()
		ask := must(svc.askSearch(ctx, k.TitleKey))
		ask.list, ask.missing = true, true
		err := p.s.personTx(ctx, func(tx *sql.Tx) error {
			_, err := svc.actIn(ctx, tx, k.TitleKey, ActionSearch, ask, 1)
			return err
		})
		if errors.Is(err, errCopied) == tc.lost {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUncheckedIsNoMissingCopy(t *testing.T) {
	for _, set := range []string{"s", ""} {
		ctx, p := t.Context(), newPosts(t)
		p.lossesOf(&set)
		key := p.store("a.mkv")
		k := must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(70)}, owner))
		must(p.bindFound(p.foundNZB(key, "a.mkv", k.TitleKey), k))
		if n := p.row(k, set).NZB; n == nil || n.Why != NZBWhyUnasked {
			t.Errorf("on %q: %+v", set, n)
		}
		svc := (&readyWorld{t: t, s: p.s, db: p.db}).upgrades()
		search := func(ask searchAsk) (j Job, err error) {
			err = p.s.personTx(ctx, func(tx *sql.Tx) (err error) {
				j, err = svc.actIn(ctx, tx, k.TitleKey, ActionSearch, ask, 1)
				return err
			})
			return j, err
		}
		ask := must(svc.askSearch(ctx, k.TitleKey))
		for name, of := range map[string]searchAsk{"list": {now: ask.now, better: ask.better, list: true}, "missing": {now: ask.now, better: ask.better, list: true, missing: true}} {
			if j, err := search(of); !errors.Is(err, errCopied) {
				t.Errorf("%s on %q: %+v, %v", name, set, j, err)
			}
		}
		if set == "" {
			continue // nobody can search there
		}
		if j, err := search(ask); err != nil || j.Kind != JobRetry {
			t.Errorf("a person's: %+v, %v", j, err)
		}
	}
}

// After an import thousands of titles can stand like that for a day. They wait, need nobody, no
// alert tells of them, and a search for all that is missing has no part in them.
func TestUnaskedNZBNeedsNobody(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	set := "s"
	p.lossesOf(&set)
	key := p.store("a.mkv")
	k, none := must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(70)}, owner)), must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(71)}, owner))
	must(p.bindFound(p.foundNZB(key, "a.mkv", k.TitleKey), k))
	if row := p.row(k, set); row.Status() != StatusWaiting || row.Warning != "" {
		t.Errorf("%s, %q", row.Status(), row.Warning)
	}
	for range 2 {
		if alerts := must(p.s.DueAlerts(ctx, p.clock.db, map[string]string{UsenetProvider: set})); len(alerts) != 0 {
			t.Errorf("alerts %+v", alerts)
		}
		p.clock.db = p.clock.db.Add(alertEvery)
	}
	check(t, newListWorker().read(ctx, p.s))
	for status, want := range map[string][]core.RatingKey{"missing": {none.TitleKey}, "": {k.TitleKey, none.TitleKey}} {
		q := must(NewListQuery("", status, "", "", false))
		asked, _, _, err := Service{Store: p.s}.asked(ctx, SearchFor{Query: &q}, time.Time{})
		check(t, err)
		var got []core.RatingKey
		for _, a := range asked {
			got = append(got, a.Key)
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", status, got, want)
		}
	}
}

// What is known of a file stays when another title gets it without being asked for.
func TestBindFoundNZBThatIsKnown(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	key, films := p.keep("s", "a.mkv", "b.mkv", "c.mkv")
	bind := func(n int64, file string) (Keep, error) {
		t.Helper()
		k := must(p.s.Add(ctx, Keep{TitleKey: core.MovieKey(n)}, owner))
		_, err := p.bindFound(p.foundNZB(key, file, k.TitleKey), k)
		return k, err
	}
	k, err := bind(70, "a.mkv")
	check(t, err)
	p.state(k, "s", "ready")
	p.state(films[0], "s", "ready")

	// Off the schedule, it comes on again.
	for _, k := range []Keep{k, films[0]} {
		must(p.s.RemoveReason(ctx, k.ID, owner))
	}
	k, err = bind(71, "a.mkv")
	check(t, err)
	p.state(k, "s", "ready")
	if c, _, ok := p.next("s"); !ok || c.File != "a.mkv" {
		t.Errorf("next is %+v, %t", c, ok)
	}

	must(p.db.ExecContext(ctx, `UPDATE keep_routes SET status='gone' WHERE item_id=?`, NZBItem("b.mkv")))
	if _, err := bind(72, "b.mkv"); !errors.Is(err, ErrStale) {
		t.Error("a lost one:", err)
	}
	p.describe(key, "c.mkv", 7)
	if _, err := bind(73, "c.mkv"); !errors.Is(err, ErrStale) {
		t.Error("one that is described otherwise than when its title got it:", err)
	}
	if rows := must(p.s.readIDs(ctx, `SELECT COUNT(*) FROM keep_routes`)); rows[0] != 3 {
		t.Errorf("%d routes", rows[0])
	}
}

// A block names an NZB by what its hold is called too, as a torrent (TestImportCanBind).
func TestImportCanBindAnNZB(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	key, title := p.store("a.mkv"), core.MovieKey(70)
	b, refused := p.foundNZB(key, "a.mkv", title), ""
	p.s.SetRepairs(RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool { return r.Name == refused }})
	for _, tc := range []struct {
		held, refused string
		want          bool
	}{{"", "", true}, {"", "n", false}, {"held", "held", false}, {"held", "n", true}} {
		must(p.db.ExecContext(ctx, `DELETE FROM keep_holds`))
		if tc.held != "" {
			must(p.s.PutHold(ctx, Hold{Protocol: core.ProtocolUsenet, ContentKey: string(key), Name: tc.held}))
		}
		refused = cmp.Or(tc.refused, "nobody")
		can := map[core.RatingKey]bool{}
		if check(t, p.s.canBind(ctx, b, AutoSlot, can)); can[title] != tc.want {
			t.Errorf("%+v: %t", tc, can[title])
		}
	}
}

// An import gives a title a further version with a file of an NZB that another title lost: it
// locks as any other writer (TestWritersOfVersionsLockInOrder), and the NZB by its own name.
func TestImportOfAnNZBLocksInOrder(t *testing.T) {
	ctx, p := t.Context(), newPosts(t)
	if store.DialectOf(p.db) != store.Postgres {
		t.Skip("row lock probe")
	}
	key, films := p.keep("s", "a.mkv", "b.mkv")
	h := must(p.s.holdOf(ctx, Hold{ContentKey: string(key)}))
	must(p.db.ExecContext(ctx, `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,why) VALUES(?,?,'s','gone',1,1,'')`, films[1].ID, h.ID))
	must(p.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=NULL WHERE keep_id=?`, films[1].ID))
	b := p.foundNZB(key, "a.mkv", films[1].TitleKey)
	run := func(ctx context.Context, tx *sql.Tx) error {
		st := p.s.WithTx(tx)
		row, err := st.keepImportedFilm(ctx, importRow{key: films[1].TitleKey, by: 7, version: "sd", profile: "SD"}, []ImportBinding{b})
		if err != nil {
			return err
		}
		bound, err := st.bindFound(ctx, 0, b, must(st.Vacancies(ctx, []int64{row})), nil)
		if err == nil && len(bound) != 1 {
			err = errors.New("nothing is bound")
		}
		return err
	}
	tables := locksInOrder(t, p.db, run)
	for _, table := range []string{"keep_holds", "keep_routes", "keep_losses"} {
		if tables[table] == 0 {
			t.Errorf("it does not go to %s", table)
		}
	}
	blocker, done := blockedWriter(t, p.db, `SELECT pg_advisory_xact_lock(CAST(? AS BIGINT))`, store.LockHash("keep/hold/usenet/"+string(key)), run)
	rows := 0
	check(t, p.s.WithTx(blocker).each(ctx, `SELECT 1 FROM keep_holds FOR UPDATE SKIP LOCKED`, func(*sql.Rows) error { rows++; return nil }))
	if rows != 1 {
		t.Error("it has the hold before the content")
	}
	check(t, errors.Join(blocker.Rollback(), <-done))
}

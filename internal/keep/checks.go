package keep

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A kept NZB is looked at again from time to time, one file at a time: each file a
// title is bound to has a route of its own (NZBItem), with its own date
// (next_due). What follows from what the providers said is decided by NZBCheck.next
// alone and written by writeNZB, also for the check that comes before another title is
// bound to the file (boundNZB). A look that was interrupted has written nothing and is
// made again.
//
// account_fp is the set of providers the file was last found on, and seen_at when.
// checked_set and checked_at are those it was last asked of, whatever they said: a
// file that was never asked of the present set comes before what is merely due.
const nzbCheckStep = 48

// NZBCheckStep is the version of Keep's schema a server has to know before a kept
// NZB is looked at.
const NZBCheckStep = nzbCheckStep

func init() {
	// check_state is an NZBState. The routes of the accounts and those of NZBs have
	// an index each, so that neither goes through the other's dates.
	store.Register("keep", nzbCheckStep, `
ALTER TABLE keep_routes ADD COLUMN checked_set TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_routes ADD COLUMN checked_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_routes ADD COLUMN check_state TEXT NOT NULL DEFAULT '';
`)
	store.Register("keep", nzbCheckStep+1, `
CREATE INDEX keep_routes_read ON keep_routes(next_due,provider_id,account_fp,hold_id) WHERE next_due IS NOT NULL AND provider_id<>' usenet';
CREATE INDEX keep_routes_nzb_due ON keep_routes(next_due,hold_id,item_id) WHERE next_due IS NOT NULL AND provider_id=' usenet';
CREATE INDEX keep_routes_nzb_set ON keep_routes(checked_set,checked_at,hold_id,item_id) WHERE next_due IS NOT NULL AND provider_id=' usenet';
DROP INDEX IF EXISTS keep_routes_due;
`)
}

const (
	// nzbMissAgain is how long after an article was found missing it is asked for
	// once more. Missing again, the copy is lost.
	nzbMissAgain = time.Hour
	// NZBSpreads is how long a post can take until every server has all of it. What it lacks
	// until then can still come.
	NZBSpreads = 2 * time.Hour
	// nzbTrouble is how long the providers can be the reason, because other posts
	// are missing too.
	nzbTrouble = 24 * time.Hour
	// nzbUnread is how long a stored NZB can be out of reach before it counts as
	// missing.
	nzbUnread = 7 * 24 * time.Hour
	// nzbLostAgain is when a lost copy that nothing has replaced is asked for again.
	nzbLostAgain = 7 * 24 * time.Hour
	nzbWait      = 30 * time.Minute // after no answer, doubling to nzbWaitMost
	nzbWaitMost  = 24 * time.Hour
)

// NZBAnswer is what a look at a file of a kept NZB came to.
type NZBAnswer uint8

const (
	NZBSilent NZBAnswer = iota // the providers did not answer all that was asked
	NZBThere                   // every article asked for is there
	// NZBUnsure: no check can prove it whole or gone. That is no word about the copy, so
	// what was known of it stays as it is, but the providers answered and the NZB was read.
	NZBUnsure
	NZBGone     // an article of it is at no provider
	NZBTroubled // so it is, and other posts are missing too
	NZBUnread   // the stored NZB cannot be read
)

// Why a kept NZB is not known to be whole (NZBState.Why).
const (
	NZBWhyMissing  = NZBIncomplete // an article of the file is gone
	NZBWhyTrouble  = "provider-trouble"
	NZBWhyUnproven = NZBUnproven
	NZBWhyUnread   = "unreadable"
	NZBWhySilent   = "no-answer"
	// Of a row only (NZBCopy.Why): it was not asked for since then.
	NZBWhyProviders = "providers-changed"
	NZBWhyUnasked   = "not-checked" // nor was it ever before (NZBUnasked)
	NZBWhyChanged   = "file-changed"
)

// NZBArticle names an article by its place in the NZB (stream.MissingArticle).
type NZBArticle struct {
	File int    `json:"file"`
	Part int    `json:"part"`
	ID   string `json:"id,omitempty"`
}

// NZBState is what one look at a file leaves for the next (keep_routes.check_state).
type NZBState struct {
	Round int  `json:"round,omitempty"` // moves the sample
	Waits int  `json:"waits,omitempty"` // looks in a row without an answer
	Whole bool `json:"whole,omitempty"` // every article is to be asked for
	// Article is asked for first: a play or the last look missed it.
	Article *NZBArticle `json:"article,omitempty"`
	Why     string      `json:"why,omitempty"`
	// Doubt: no check could prove the file, and every article of it was not found since. Why
	// is only the last reason.
	Doubt bool `json:"doubt,omitempty"`
	// Trouble is since when other posts are missing as well, Unread since when the
	// NZB cannot be read, both in milliseconds and without an answer in between that
	// says otherwise.
	Trouble int64 `json:"trouble,omitempty"`
	Unread  int64 `json:"unread,omitempty"`
	// Missed is since when the set that the file was last found on lacks an article, while
	// another set is the one that was asked last (first_miss_at is of that one).
	Missed int64 `json:"missed,omitempty"`
	// Found is when every article was last found, on the set that the file counts as found
	// on, in milliseconds. A sample can pass over what is missing.
	Found int64 `json:"found,omitempty"`
}

func (s NZBState) encode() string {
	if s == (NZBState{}) {
		return ""
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// open reports that something was heard of the file since every article of it was found, which a
// later look is to settle.
func (s NZBState) open() bool {
	s.Round, s.Found = 0, 0
	return s != NZBState{}
}

func parseNZBState(raw string) (s NZBState) {
	if raw == "" || json.Unmarshal([]byte(raw), &s) != nil {
		return NZBState{}
	}
	s.Doubt = s.Doubt || s.Why == NZBWhyUnproven // from before there was a field for it
	return s
}

// NZBCheck is a file of a kept NZB as it is stored.
type NZBCheck struct {
	Hold      int64
	Item      string
	Key       vault.Key
	Name      string // the release's
	File      string
	Sum       int64 // the file's description when it was bound or last proven (payload_crc)
	Described bool  // the vault still describes it so, for every title that has it
	Title     core.RatingKey
	Story     Story

	Set       string // it was last found on
	Asked     string // the one it was last asked of
	Status    RouteStatus
	SeenAt    time.Time
	CheckedAt time.Time
	KeptAt    time.Time
	State     NZBState

	missed  time.Time // an article was missing, on Asked (NZBState.Missed)
	due     time.Time // zero while nobody is bound to it
	updated int64
}

// Second reports whether an article of the file was missing the last time, on set:
// the next answer decides.
func (c NZBCheck) Second(set string) bool { return !c.missedOn(set).IsZero() }

// missedOn is since when an article of the file is missing on set: a miss counts for the
// providers that it was found on alone.
func (c NZBCheck) missedOn(set string) time.Time {
	switch set {
	case c.Asked:
		return c.missed
	case c.Set:
		return fromMS(c.State.Missed)
	}
	return time.Time{}
}

// Doubtful reports whether an answer could not prove the file. Only a look at every article
// ends that, whatever came between.
func (c NZBCheck) Doubtful() bool { return c.State.Doubt }

// NZBResult is what a look found.
type NZBResult struct {
	Answer  NZBAnswer
	Whole   bool // every article was asked for
	Article *NZBArticle
	Posted  time.Time
	// Again is when a file that was found is asked for again, if that is decided; zero:
	// NextNZBLook.
	Again time.Time
	// Proof is the file as the stored NZB describes it now, when that is to be
	// written down; it is by the record that was checked (Binding.Prove).
	Proof *Binding
	// Missing are files of other posts that lacked an article when they were asked
	// to tell the providers' trouble from the post's (NZBControl), and it was the
	// post's.
	Missing []NZBCheck
}

// nzbNext is what is written after a look.
type nzbNext struct {
	set, asked   string
	status       RouteStatus
	seen, missed time.Time
	state        NZBState
	due          time.Time
}

// rank is the line that it stands in from then on.
func (n nzbNext) rank() int {
	switch {
	case n.status != RoutePresent:
		return nzbUsual
	case !n.missed.IsZero() || n.state.Article != nil || n.set != NZBUnasked && n.state.Whole:
		return nzbUrgent
	case n.set == NZBUnasked:
		return nzbNew
	}
	return nzbUsual
}

// NextNZBLook is when a file that was found is asked for again: after as long
// again as its post is old, for posts are mostly taken down early. spread, around
// 1, keeps many from coming due together.
func NextNZBLook(now, posted time.Time, spread float64) time.Time {
	const day = 24 * time.Hour
	wait := 30 * day
	if !posted.IsZero() {
		wait = min(max(now.Sub(posted), day), wait)
	}
	return now.Add(time.Duration(float64(wait) * spread))
}

// next is the one rule for that.
func (c NZBCheck) next(set string, r NZBResult, now time.Time, spread float64) nzbNext {
	n := nzbNext{set: c.Set, asked: set, status: c.Status, seen: c.SeenAt, missed: c.missedOn(set), state: c.State}
	if n.state.Missed = 0; c.Asked != set { // what another set lacked says nothing of this one
		n.state.Trouble, n.state.Waits = 0, 0
	}
	if set != c.Set {
		n.state.Missed = ms(c.missedOn(c.Set))
	}
	if r.Answer == NZBThere || r.Answer == NZBUnsure || r.Answer == NZBGone {
		n.state.Trouble = 0
	}
	if r.Answer != NZBSilent && r.Answer != NZBUnread { // the NZB was read
		if since := n.state.Unread; since != 0 {
			// Whoever found it missing since then could not read it, and no more.
			if ms(n.missed) >= since {
				n.missed = time.Time{}
			}
			if n.state.Missed >= since {
				n.state.Missed = 0
			}
		}
		if n.state.Unread = 0; n.state.Why == NZBWhyUnread {
			n.state.Why = ""
		}
	}
	again := r.Again
	if again.IsZero() {
		again = NextNZBLook(now, r.Posted, spread)
	}
	past := func(since int64, d time.Duration) bool { return since != 0 && !now.Before(fromMS(since).Add(d)) }
	wait := func(why string, most time.Duration) nzbNext {
		n.due = now.Add(min(nzbWait<<min(n.state.Waits, 11), most))
		// Not past the time from which the answer counts.
		for since, d := range map[int64]time.Duration{n.state.Trouble: nzbTrouble, n.state.Unread: nzbUnread} {
			if end := fromMS(since).Add(d); since != 0 && end.After(now) {
				n.due = earliest(n.due, end)
			}
		}
		n.state.Waits++
		if n.state.Why = why; c.Status == RouteGone {
			n.state.Why, n.due = c.State.Why, now.Add(nzbLostAgain)
		}
		return n
	}
	// on: the file counts as found, or as lost, on set from now on.
	on := func() {
		if n.set != set {
			n.set, n.state.Found = set, 0
		}
		n.state.Missed = 0
	}
	// gone: the file is missing for certain, for the first time or again.
	gone := func(why string, again bool) nzbNext {
		n.state.Whole, n.state.Why, n.state.Waits = true, why, 0
		sure := n.missed.Add(nzbMissAgain)
		if spread := r.Posted.Add(NZBSpreads); !r.Posted.After(n.missed) {
			sure = latest(sure, spread)
		}
		switch {
		case c.Status == RouteGone, again, !n.missed.IsZero() && !now.Before(sure):
			on()
			n.status, n.due = RouteGone, now.Add(nzbLostAgain)
			if n.missed.IsZero() {
				n.missed = now
			}
		case n.missed.IsZero() || n.missed.After(now): // a clock went back
			n.missed, n.due = now, now.Add(nzbMissAgain)
		default:
			n.due = sure
		}
		return n
	}
	switch r.Answer {
	case NZBUnsure:
		n.state.Round++
		n.state.Doubt = true
		if c.Status == RouteGone || c.Set != set || !n.missed.IsZero() || r.Proof != nil {
			// What is open stays open. It will hardly be told soon, so the waits have no
			// end at a day: each look asks for every article.
			return wait(NZBWhyUnproven, again.Sub(now))
		}
		n.state.Waits, n.state.Why, n.due = 0, NZBWhyUnproven, again
		return n
	case NZBThere:
		on()
		n.seen, n.state.Waits, n.due = now, 0, again
		if n.state.Round++; r.Whole {
			n.status, n.missed = RoutePresent, time.Time{}
			n.state.Whole, n.state.Article, n.state.Why, n.state.Doubt, n.state.Found = false, nil, "", false, ms(now)
		}
		if n.state.Why == NZBWhySilent {
			n.state.Why = ""
		}
		if n.state.Why == "" && n.state.Doubt {
			n.state.Why = NZBWhyUnproven
		}
		return n
	case NZBGone:
		n.state.Article = r.Article
		return gone(NZBWhyMissing, false)
	case NZBTroubled:
		n.state.Article, n.state.Whole = r.Article, true
		if past(n.state.Trouble, nzbTrouble) {
			return gone(NZBWhyMissing, true)
		}
		n.state.Trouble = cmp.Or(n.state.Trouble, ms(now))
		return wait(NZBWhyTrouble, nzbWaitMost)
	case NZBUnread:
		if past(n.state.Unread, nzbUnread) {
			return gone(NZBWhyUnread, false)
		}
		n.state.Unread = cmp.Or(n.state.Unread, ms(now))
		return wait(NZBWhyUnread, nzbWaitMost)
	}
	return wait(cmp.Or(n.state.Why, NZBWhySilent), nzbWaitMost)
}

// NZBItem is the item of the route to a file of a kept NZB. A posting has no item.
// Each of its files has an identity of its own, so that no episode's evidence takes
// another's place.
func NZBItem(file string) string { return fmt.Sprintf("member:%x", sha256.Sum256([]byte(file))) }

const (
	nzbRoutes = `SELECT r.hold_id,r.item_id,r.selection,r.account_fp,r.checked_set,r.status,r.seen_at,r.checked_at,r.first_miss_at,r.check_state,r.next_due,r.updated_at,h.vault_key,h.name,h.created_at
 FROM keep_routes r JOIN keep_holds h ON h.id=r.hold_id WHERE r.provider_id=' usenet'`
	nzbSelect = nzbRoutes + ` AND r.next_due IS NOT NULL`
	// A file has one route, and writeNZB leaves no other. Of several that an older version
	// left, the one on the present set counts, else the newest.
	nzbFirst  = ` CASE WHEN r.account_fp=? THEN 0 ELSE 1 END,r.checked_at DESC,r.updated_at DESC,r.account_fp`
	nzbOfFile = ` AND r.hold_id=? AND r.item_id=? ORDER BY` + nzbFirst + ` LIMIT 1`
	nzbInLine = nzbSelect + ` AND r.check_rank=? AND r.next_due<=? ORDER BY r.next_due,r.hold_id,r.item_id LIMIT 1`
	// Never asked of the present set: on both sides of it in the index, and below the mark of those
	// that nobody was asked for yet (NZBUnasked).
	nzbUnaskedBelow = nzbSelect + ` AND r.checked_set<? ORDER BY r.checked_set DESC,r.checked_at DESC LIMIT 1`
	nzbUnaskedAbove = nzbSelect + ` AND r.checked_set>? AND r.checked_set<'` + NZBUnasked + `' ORDER BY r.checked_set,r.checked_at LIMIT 1`
	nzbDue          = nzbSelect + ` AND r.next_due<=? ORDER BY r.next_due,r.hold_id,r.item_id LIMIT 1` // before importNZBStep
	nzbNextInLine   = `SELECT MIN(next_due) FROM keep_routes WHERE next_due IS NOT NULL AND provider_id=' usenet' AND check_rank=?`
	nzbNextDue      = `SELECT MIN(next_due) FROM keep_routes WHERE next_due IS NOT NULL AND provider_id=' usenet'`
	// Whom NZBControl takes, from the first of these that have any. Those that were
	// found when they were last asked for, on the present set. No equality of the two
	// times: PostgreSQL would expect next to none, and sort them.
	nzbGoodOnes = nzbSelect + ` AND ` + nzbWhole + ` AND r.hold_id<>? ORDER BY r.checked_at DESC,r.hold_id DESC,r.item_id DESC LIMIT ?`
	// Those it did not find or that nobody answered for.
	nzbBadOnes = nzbSelect + ` AND r.checked_set=? AND (r.account_fp<>r.checked_set OR r.seen_at<r.checked_at OR r.first_miss_at IS NOT NULL)` + nzbControls + ` ORDER BY r.checked_at DESC,r.hold_id DESC,r.item_id DESC LIMIT ?`
	// And those it was never asked for.
	nzbOldBelow = nzbSelect + ` AND r.checked_set<?` + nzbControls + ` ORDER BY r.checked_set DESC,r.checked_at DESC LIMIT ?`
	nzbOldAbove = nzbSelect + ` AND r.checked_set>? AND r.checked_set<'` + NZBUnasked + `'` + nzbControls + ` ORDER BY r.checked_set,r.checked_at LIMIT ?`
	// nzbWhole is what whole means for a file of a kept NZB: found when its articles were last
	// asked for, on the set of providers that it is asked with, whoever that was for.
	nzbWhole = `r.checked_set=? AND r.account_fp=r.checked_set AND r.seen_at>=r.checked_at AND r.first_miss_at IS NULL` + nzbKnown
	// A lost copy says nothing of the providers, nor does one that no check can prove
	// or whose NZB cannot be read (NZBState).
	nzbKnown    = ` AND r.status='present' AND r.check_state NOT LIKE '%"doubt":true%' AND r.check_state NOT LIKE '%"unread":%'`
	nzbControls = nzbKnown + ` AND r.hold_id<>?`
)

// nzbOtherwise: the NZB h says something else of the file of b than when it was proven for
// that title.
const nzbOtherwise = `NOT EXISTS(SELECT 1 FROM vault_members m WHERE m.key=h.vault_key AND m.file_sum=b.payload_crc)`

// otherwiseNZB reports whether that is so for any title that has the file.
func (s *Store) otherwiseNZB(ctx context.Context, hold int64, file string) (yes bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE b.hold_id=? AND b.file_path=? AND `+nzbOtherwise+`)`, hold, file).Scan(&yes)
	return yes, err
}

func (s *Store) nzbChecks(ctx context.Context, query string, args ...any) (out []NZBCheck, err error) {
	err = s.each(ctx, query, func(rows *sql.Rows) error {
		var c NZBCheck
		var selection, state string
		var seen, checked, created int64
		var missed, due sql.NullInt64
		if err := rows.Scan(&c.Hold, &c.Item, &selection, &c.Set, &c.Asked, &c.Status, &seen, &checked, &missed, &state, &due, &c.updated, &c.Key, &c.Name, &created); err != nil {
			return err
		}
		var files Selection
		if err := json.Unmarshal([]byte(selection), &files); err != nil {
			return err
		}
		if len(files.Paths) == 1 {
			c.File = files.Paths[0]
		}
		c.SeenAt, c.CheckedAt, c.KeptAt, c.missed, c.due, c.State = fromMS(seen), fromMS(checked), fromMS(created), fromMS(missed.Int64), fromMS(due.Int64), parseNZBState(state)
		out = append(out, c)
		return nil
	}, args...)
	return out, err
}

// The line that a due file stands in (keep_routes.check_rank), in their order.
const (
	nzbUrgent = iota // a play missed something, its record changed, or it is to be looked at twice
	nzbUsual
	nzbNew // an import brought it, and nobody found it yet: these can be thousands
)

// NextNZBCheck returns the file of a kept NZB to look at now: one that is urgent, else one that
// was found on another set of providers and never asked for on the present one, else the one
// that is due longest, else the one of those that an import brought. ok is
// false while there is none, and then wait is how long; 0 for ever.
func (s *Store) NextNZBCheck(ctx context.Context, set string) (c NZBCheck, wait time.Duration, ok bool, err error) {
	if known, err := s.applied(ctx, "keep", nzbCheckStep); err != nil || !known || set == "" {
		return c, 0, false, err
	}
	ranked, err := s.applied(ctx, "keep", importNZBStep)
	if err != nil {
		return c, 0, false, err
	}
	for {
		now, err := s.DatabaseTime(ctx)
		if err != nil {
			return c, 0, false, err
		}
		type ask struct {
			query string
			args  []any
		}
		line := []ask{{nzbUnaskedBelow, []any{set}}, {nzbUnaskedAbove, []any{set}}, {nzbDue, []any{ms(now)}}}
		if ranked {
			line = []ask{{nzbInLine, []any{nzbUrgent, ms(now)}}, line[0], line[1], {nzbInLine, []any{nzbUsual, ms(now)}}, {nzbInLine, []any{nzbNew, ms(now)}}}
		}
		var found []NZBCheck
		for _, q := range line {
			if found, err = s.nzbChecks(ctx, q.query, q.args...); err != nil {
				return c, 0, false, err
			} else if len(found) > 0 {
				break
			}
		}
		if len(found) == 0 {
			next := []ask{{nzbNextDue, nil}}
			if ranked {
				next = []ask{{nzbNextInLine, []any{nzbUrgent}}, {nzbNextInLine, []any{nzbUsual}}, {nzbNextInLine, []any{nzbNew}}}
			}
			for _, q := range next {
				var due sql.NullInt64
				if err := s.db.QueryRowContext(ctx, q.query, q.args...).Scan(&due); err != nil {
					return c, 0, false, err
				} else if in := max(fromMS(due.Int64).Sub(now), time.Millisecond); due.Valid && (wait == 0 || in < wait) {
					wait = in
				}
			}
			return c, wait, false, nil
		}
		if found, err = s.nzbChecks(ctx, nzbSelect+nzbOfFile, found[0].Hold, found[0].Item, set); err != nil {
			return c, 0, false, err
		} else if len(found) == 0 {
			continue // let go just now
		}
		c = found[0]
		var story string
		var otherwise int
		// A title that has it as something else goes first: what is proven for it then is
		// written for all of them (proveNZB).
		err = s.db.QueryRowContext(ctx, `SELECT b.title_key,COALESCE(b.payload_crc,0),b.story,CASE WHEN `+nzbOtherwise+` THEN 1 ELSE 0 END AS otherwise
 FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE b.hold_id=? AND b.file_path=? ORDER BY otherwise DESC,b.keep_id LIMIT 1`, c.Hold, c.File).Scan(&c.Title, &c.Sum, &story, &otherwise)
		if err == nil {
			c.Story, c.Described = parseStory(story, ""), otherwise == 0
			return c, 0, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return c, 0, false, err
		}
		// Nobody is bound to it any more.
		if _, err := s.fenced(ctx, func(st *Store) (int64, error) {
			if err := st.lockHolds(ctx, c.Hold); err != nil {
				return 0, err
			}
			if err := st.lockHoldRoutes(ctx, c.Hold); err != nil {
				return 0, err
			}
			return 0, st.scheduleNZB(ctx, c.Hold)
		}); err != nil {
			return c, 0, false, err
		}
	}
}

// NZBControl are up to n files of other posts than c's, one of each, that can tell
// whether c's post lacks an article or the providers have trouble: first those that the
// present set had when it was last asked for them, then the others that are kept. So
// a post is alone only where no other is kept, however long an outage lasts.
func (s *Store) NZBControl(ctx context.Context, c NZBCheck, set string, n int) (out []NZBCheck, err error) {
	for _, query := range []string{nzbGoodOnes, nzbBadOnes, nzbOldBelow, nzbOldAbove} {
		if len(out) == n {
			break
		}
		found, err := s.nzbChecks(ctx, query, set, c.Hold, 16*n)
		if err != nil {
			return nil, err
		}
		for _, f := range found {
			if len(out) < n && !slices.ContainsFunc(out, func(o NZBCheck) bool { return o.Hold == f.Hold }) {
				out = append(out, f)
			}
		}
	}
	return out, nil
}

// nzbWord is what the lists and Play are told of a copy: where it was found, and which
// providers lack it since.
type nzbWord struct {
	status     RouteStatus
	set        string
	lacks      bool   // set does
	lacksAsked string // the one asked last, if it does
}

func (c NZBCheck) word() nzbWord {
	w := nzbWord{status: c.Status, set: c.Set, lacks: !c.missedOn(c.Set).IsZero()}
	if !c.missedOn(c.Asked).IsZero() {
		w.lacksAsked = c.Asked
	}
	return w
}

// WriteNZBCheck writes down what a look at c on set found. ErrStale: the route, or
// the stored NZB, is not as it was read, and what was found counts for nothing.
func (s *Store) WriteNZBCheck(ctx context.Context, c NZBCheck, set string, r NZBResult, spread float64) error {
	told := false
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		proven := r.Proof != nil && r.Answer == NZBThere
		if proven {
			if err := st.proveNZB(ctx, c, *r.Proof); err != nil {
				return 0, err
			}
		}
		holds := []int64{c.Hold}
		for _, o := range r.Missing {
			holds = append(holds, o.Hold)
		}
		slices.Sort(holds)
		if err := st.lockHolds(ctx, holds...); err != nil {
			return 0, err
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		n := c.next(set, r, now, spread)
		told = n.status != c.Status
		if err := st.lockHoldRoutes(ctx, holds...); err != nil {
			return 0, err
		}
		if err := st.writeNZB(ctx, c, n, now, now, ` AND next_due IS NOT NULL`, proven, EvidenceHold(c.Hold)); err != nil {
			return 0, err
		}
		if told {
			if err := st.changeLosses(ctx, lossChange{holds: []int64{c.Hold}, at: now}); err != nil {
				return 0, err
			}
		}
		for _, o := range r.Missing { // each in its own turn
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=? WHERE hold_id=? AND provider_id=? AND item_id=? AND next_due>?`, ms(now), o.Hold, UsenetProvider, o.Item, ms(now)); err != nil {
				return 0, err
			}
		}
		if told {
			return 1, st.notify(ctx, st.db.(*sql.Tx))
		}
		return 1, nil
	})
	if err == nil && told {
		s.wake(ctx)
	}
	return err
}

// writeNZB writes n, which follows from a check of c that was made at a time. told hears of
// it if it changes what anybody goes by, or in any case (tell). The hold and its routes are
// locked; only is what else has to hold for the route. The file has no other route then.
func (s *Store) writeNZB(ctx context.Context, c NZBCheck, n nzbNext, at, now time.Time, only string, tell bool, told ...string) error {
	turned := n.status != c.Status
	if turned {
		if err := s.noteCopies(ctx, map[int64]string{c.Hold: UsenetProvider}); err != nil {
			return err
		}
	}
	after := NZBCheck{Set: n.set, Asked: n.asked, Status: n.status, missed: n.missed, State: n.state}
	if tell || after.word() != c.word() {
		if err := s.evidence(ctx, s.db, told...); err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_routes WHERE hold_id=? AND provider_id=? AND item_id=? AND account_fp<>?`, c.Hold, UsenetProvider, c.Item, c.Set); err != nil {
		return err
	}
	var missed, gone any
	if !n.missed.IsZero() {
		missed = ms(n.missed)
	}
	if n.status == RouteGone && turned {
		gone = ms(now)
	}
	if err := changed(s.db.ExecContext(ctx, `UPDATE keep_routes SET account_fp=?,status=?,seen_at=?,first_miss_at=?,gone_at=COALESCE(CAST(? AS BIGINT),gone_at),misses=?,checked_set=?,checked_at=?,check_state=?,next_due=?,updated_at=?
 WHERE hold_id=? AND provider_id=? AND item_id=? AND account_fp=? AND updated_at=?`+only,
		n.set, n.status, ms(n.seen), missed, gone, store.BoolInt(!n.missed.IsZero()), n.asked, ms(at), n.state.encode(), ms(n.due), max(ms(now), c.updated+1),
		c.Hold, UsenetProvider, c.Item, c.Set, c.updated)); err != nil {
		return err
	}
	// Without an answer it stays in the line that it is in, or gets urgent.
	if rank := n.rank(); rank == nzbUrgent || n.state.Waits == 0 {
		return s.rankNZB(ctx, c.Hold, c.Item, rank)
	}
	return nil
}

// boundNZB writes what the check found that was made before a title is bound to the file
// of r: every article (SeenAt), or no proof. It is a look like any other, so without proof
// what is known of the file stays, and it is no copy for another title if it is lost, or
// described otherwise than when it was proven for one (ErrStale). A proof is this title's
// alone, for the others' rows come before the hold (locks.go): they get theirs by the next
// look, which is due at once. The hold and its routes are locked.
func (s *Store) boundNZB(ctx context.Context, r Route, selection string, now time.Time, told ...string) error {
	found, err := s.nzbChecks(ctx, nzbRoutes+nzbOfFile, r.HoldID, r.ItemID, r.AccountFP)
	if err != nil {
		return err
	}
	c := NZBCheck{Hold: r.HoldID, Item: r.ItemID, Set: r.AccountFP, Asked: r.AccountFP, Status: RoutePresent}
	if len(found) > 0 {
		c = found[0]
	} else if err := s.noteCopies(ctx, map[int64]string{c.Hold: UsenetProvider}); err != nil {
		return err
	} else if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,updated_at) VALUES(?,?,?,?,?,?,?,0)`,
		c.Hold, UsenetProvider, c.Set, c.Item, selection, r.Origin, c.Status); err != nil {
		return err
	}
	result, at := NZBResult{Answer: NZBThere, Whole: true, Again: r.CheckAgain}, r.CheckedAt
	if r.SeenAt.IsZero() {
		result.Answer = NZBUnsure
	}
	if at.IsZero() {
		at = now
	}
	n := c.next(r.AccountFP, result, at, 1)
	otherwise, err := s.otherwiseNZB(ctx, c.Hold, c.File)
	if err != nil {
		return err
	}
	if n.status == RouteGone || otherwise && result.Answer != NZBThere {
		return ErrStale
	}
	if otherwise {
		n.due = now
	}
	// A look that is due is still made, for what it was to find out: more than whether the file is
	// there at all.
	if !c.due.IsZero() && !c.due.After(now) && !(c.Set == NZBUnasked && result.Answer == NZBThere) {
		n.due, n.state.Whole, n.state.Article = c.due, c.State.Whole, c.State.Article
	}
	return s.writeNZB(ctx, c, n, at, now, "", len(found) == 0, told...)
}

// proveNZB writes that the file c is described as in proof, with its size, for all titles
// bound to it, whatever they had it as, and in the vault. They come before the hold and
// its routes (locks.go). Another size is a change of the copy, so the binding's revision goes
// up: what was judged by the size before counts for nothing. The title's work is about the
// same copy still and goes on, as does the mark of a renumbered title.
func (s *Store) proveNZB(ctx context.Context, c NZBCheck, b Binding) error {
	p := b.proof
	if p == nil || !p.nzb || p.key != string(c.Key) || p.path != c.File {
		return ErrStale
	}
	lock := store.ForUpdate(store.DialectOf(s.pool))
	const ofFile = `hold_id=? AND file_path=?`
	titles, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE id IN (SELECT keep_id FROM keep_bindings WHERE `+ofFile+`)`+rowOrder+lock, c.Hold, c.File)
	if err != nil {
		return err
	}
	jobs, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE (keep_id,title_key,binding_revision) IN (SELECT keep_id,title_key,revision FROM keep_bindings WHERE `+ofFile+` AND file_size<>?)`, c.Hold, c.File, p.size)
	if err != nil {
		return err
	}
	bound, err := s.readIDs(ctx, `SELECT keep_id FROM keep_bindings WHERE `+ofFile+` ORDER BY keep_id,title_key`+lock, c.Hold, c.File)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(bound, func(id int64) bool { return !slices.Contains(titles, id) }) {
		return ErrStale // it was bound just now, and is not locked in order
	}
	var crc int64
	if err := s.db.QueryRowContext(ctx, `SELECT crc FROM vault_releases WHERE key=? AND dead=0`+lock, c.Key).Scan(&crc); errors.Is(err, sql.ErrNoRows) || err == nil && crc != p.crc {
		return ErrStale
	} else if err != nil {
		return err
	}
	if err := changed(s.db.ExecContext(ctx, `UPDATE vault_members SET file_sum=? WHERE key=? AND member=? AND size=?`, p.sum, c.Key, p.member, p.size)); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_bindings SET revision=revision+1,renumbered_revision=CASE WHEN renumbered_revision=revision THEN revision+1 END WHERE `+ofFile+` AND file_size<>?`, c.Hold, c.File, p.size); err != nil {
		return err
	}
	for part := range slices.Chunk(jobs, 256) {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_jobs SET binding_revision=binding_revision+1 WHERE id IN (`+marks(len(part))+`)`, anys(part)...); err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_bindings SET payload_crc=?,file_size=? WHERE `+ofFile, p.sum, p.size, c.Hold, c.File); err != nil {
		return err
	}
	return s.refreshNeeds(ctx, ` WHERE b.hold_id=? AND b.file_path=?`, c.Hold, c.File)
}

// LostNZB reports whether no title gets a file of the stored NZB key without proof, as
// boundNZB has it: it is lost, or described otherwise than when it was proven for a title
// that has it. Only a check that finds it ends that. here: it was found missing on set, not
// longer ago than such a one is asked for again, so no title has to ask for it.
func (s *Store) LostNZB(ctx context.Context, key vault.Key, file, set string) (lost, here bool, err error) {
	if ok, err := s.applied(ctx, "keep", nzbCheckStep); err != nil || !ok {
		return false, false, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, false, err
	}
	var hold int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM keep_holds WHERE protocol=? AND content_key=?`, UsenetProtocol, key).Scan(&hold); errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	} else if err != nil {
		return false, false, err
	}
	found, err := s.nzbChecks(ctx, nzbRoutes+nzbOfFile, hold, NZBItem(file), set)
	if err != nil || len(found) == 0 {
		return false, false, err
	}
	c := found[0]
	if c.Status != RouteGone {
		lost, err = s.otherwiseNZB(ctx, hold, file)
		return lost, false, err
	}
	return true, c.Set == set && c.Asked == set && c.CheckedAt.After(now.Add(-nzbLostAgain)), nil
}

// scheduleNZB takes the files of a kept NZB off the schedule that no title is bound
// to any more, though others of it still are. The hold and its routes are locked.
func (s *Store) scheduleNZB(ctx context.Context, hold int64) error {
	if ok, err := s.applied(ctx, "keep", nzbCheckStep); err != nil || !ok {
		return err
	}
	items := map[string]bool{}
	if err := s.each(ctx, `SELECT item_id FROM keep_routes WHERE hold_id=? AND provider_id=? AND next_due IS NOT NULL`, func(rows *sql.Rows) error {
		var item string
		err := rows.Scan(&item)
		items[item] = true
		return err
	}, hold, UsenetProvider); err != nil || len(items) == 0 {
		return err
	}
	if err := s.each(ctx, `SELECT DISTINCT file_path FROM keep_bindings WHERE hold_id=?`, func(rows *sql.Rows) error {
		var file string
		err := rows.Scan(&file)
		delete(items, NZBItem(file))
		return err
	}, hold); err != nil {
		return err
	}
	for _, item := range slices.Sorted(maps.Keys(items)) {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=NULL WHERE hold_id=? AND provider_id=? AND item_id=?`, hold, UsenetProvider, item); err != nil {
			return err
		}
	}
	return nil
}

// NZBUnasked stands for the set of providers of a file that a title was bound to before
// anybody asked for it: it is known which file it is, and not whether it is there. No set is
// called so. So the copy is unconfirmed, comes after all that have a date, and is Ready,
// or lost, by a look that found every article, or missed one. A look that is not sure leaves
// it as it is.
const NZBUnasked = "unasked"

// foundNZB has a title get the file of an NZB that nobody asked for (NZBUnasked). What is
// known of the file by others who have it stays as it is, and one that is lost, or described
// otherwise than when it was proven for one of them, is no copy: ErrStale (LostNZB). The hold and
// its routes are locked.
func (s *Store) foundNZB(ctx context.Context, r Route) error {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	known, err := s.nzbChecks(ctx, nzbRoutes+nzbOfFile, r.HoldID, r.ItemID, NZBUnasked)
	if err != nil {
		return err
	}
	if len(known) > 0 {
		if otherwise, err := s.otherwiseNZB(ctx, r.HoldID, known[0].File); err != nil || otherwise || known[0].Status == RouteGone {
			return cmp.Or(err, ErrStale)
		}
		// It can be off the schedule since nobody had it.
		_, err = s.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=COALESCE(next_due,CAST(? AS BIGINT)) WHERE hold_id=? AND provider_id=? AND item_id=?`, ms(now), r.HoldID, r.ProviderID, r.ItemID)
		return err
	}
	r.AccountFP, r.Origin, r.CheckAgain = NZBUnasked, OriginServed, now
	if err := s.putRoute(ctx, r, nil); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE keep_routes SET checked_at=0,checked_set=?,check_rank=?,check_state=? WHERE hold_id=? AND provider_id=? AND item_id=?`, NZBUnasked, nzbNew, NZBState{Whole: true}.encode(), r.HoldID, r.ProviderID, r.ItemID)
	return err
}

// rankNZB puts the file of a route in the line that it belongs to.
func (s *Store) rankNZB(ctx context.Context, hold int64, item string, rank int) error {
	if ok, err := s.applied(ctx, "keep", importNZBStep); err != nil || !ok {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET check_rank=? WHERE hold_id=? AND provider_id=? AND item_id=? AND check_rank<>?`, rank, hold, UsenetProvider, item, rank)
	return err
}

// KeptNZB are the files of the stored NZB key that are on the schedule.
func (s *Store) KeptNZB(ctx context.Context, key vault.Key) (files []string, err error) {
	if ok, err := s.applied(ctx, "keep", nzbCheckStep); err != nil || !ok {
		return nil, err
	}
	checks, err := s.nzbChecks(ctx, nzbSelect+` AND r.hold_id=(SELECT id FROM keep_holds WHERE protocol='usenet' AND content_key=?) ORDER BY r.item_id`, key)
	for _, c := range checks {
		files = append(files, c.File)
	}
	return files, err
}

// MissedArticle has files of the stored NZB key looked at now, every article of them
// and that one first: a play did not get it, and they need it; nil if it is not known.
// The rest of a pack is left alone. It reports whether there were any.
func (s *Store) MissedArticle(ctx context.Context, key vault.Key, article *NZBArticle, files []string) (bool, error) {
	if len(files) == 0 {
		return false, nil
	}
	return s.lookAtNZB(ctx, key, func(c NZBCheck, _ bool) (NZBState, bool) {
		if !slices.Contains(files, c.File) {
			return NZBState{}, false
		}
		if c.State.Whole = true; article != nil {
			c.State.Article = article
		}
		return c.State, true
	})
}

// RecordChanged has the files of the stored NZB key looked at whose record says
// something else now: it describes the file otherwise, or somebody has marked the
// posting as dead since the file was asked for. The mark of a play is left to
// MissedArticle: it says which article.
func (s *Store) RecordChanged(ctx context.Context, key vault.Key) (bool, error) {
	return s.lookAtNZB(ctx, key, func(c NZBCheck, dead bool) (NZBState, bool) { return c.State, dead || !c.Described })
}

func (s *Store) lookAtNZB(ctx context.Context, key vault.Key, due func(c NZBCheck, dead bool) (NZBState, bool)) (some bool, err error) {
	if ok, err := s.applied(ctx, "keep", nzbCheckStep); err != nil || !ok {
		return false, err
	}
	var hold int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM keep_holds WHERE protocol='usenet' AND content_key=?`, key).Scan(&hold); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		if err := st.lockHolds(ctx, hold); err != nil {
			return err
		}
		if err := st.lockHoldRoutes(ctx, hold); err != nil {
			return err
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		checks, err := st.nzbChecks(ctx, nzbSelect+` AND r.hold_id=? ORDER BY r.item_id`, hold)
		if err != nil {
			return err
		}
		var marked int64
		if err := tx.QueryRowContext(ctx, `SELECT health_at FROM vault_releases WHERE key=? AND dead=0 AND health=? AND SUBSTR(outcome_scope,1,2)<>?`, key, vault.HealthDead, vault.PlaybackScopePrefix).Scan(&marked); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		otherwise := map[string]bool{}
		if err := st.each(ctx, `SELECT DISTINCT b.file_path FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE b.hold_id=? AND `+nzbOtherwise, func(rows *sql.Rows) error {
			var file string
			err := rows.Scan(&file)
			otherwise[file] = true
			return err
		}, hold); err != nil {
			return err
		}
		for _, c := range checks {
			c.Described = !otherwise[c.File]
			state, look := due(c, marked != 0 && marked*1000 >= ms(c.CheckedAt))
			if !look {
				continue
			}
			some = true
			if _, err := tx.ExecContext(ctx, `UPDATE keep_routes SET check_state=?,next_due=CASE WHEN next_due>? THEN CAST(? AS BIGINT) ELSE next_due END,updated_at=? WHERE hold_id=? AND provider_id=? AND account_fp=? AND item_id=?`,
				state.encode(), ms(now), ms(now), max(ms(now), c.updated+1), c.Hold, UsenetProvider, c.Set, c.Item); err != nil {
				return err
			}
			if err := st.rankNZB(ctx, c.Hold, c.Item, nzbUrgent); err != nil {
				return err
			}
		}
		if !some {
			return nil
		}
		return s.notify(ctx, tx)
	})
	if err != nil {
		return false, err
	}
	if some {
		s.wake(ctx)
	}
	return some, nil
}

// NZBCopy is a title's file in a kept NZB as it was last looked at.
type NZBCopy struct {
	SeenAt    time.Time // when it was last found on the present set; zero: never
	CheckedAt time.Time
	Next      time.Time
	Why       string
	// Moved: it was found, but on another set than the present one, or is still to be
	// asked for (NZBUnasked). The stored NZB still plays.
	Moved bool

	unconfirmed, missed, gone bool
	// found is when every article was last found on the present set; zero: never, or all are
	// to be asked for again.
	found time.Time
}

// nzbCopies reads the files of kept NZBs of the holds by hold and item, as they are
// for the present set of providers.
func (s *Store) nzbCopies(ctx context.Context, holds []int64, set string) (map[int64]map[string]NZBCopy, error) {
	out := map[int64]map[string]NZBCopy{}
	if ok, err := s.applied(ctx, "keep", nzbCheckStep); err != nil || !ok {
		return out, err
	}
	for part := range slices.Chunk(holds, 256) {
		if err := s.each(ctx, `SELECT hold_id,item_id,account_fp,checked_set,status,seen_at,checked_at,first_miss_at,check_state,COALESCE(next_due,0) FROM keep_routes r WHERE provider_id=' usenet' AND hold_id IN (`+marks(len(part))+`) ORDER BY hold_id,item_id,`+nzbFirst, func(rows *sql.Rows) error {
			var hold, seen, checked, due int64
			var item, on, asked, state string
			var status RouteStatus
			var missed sql.NullInt64
			if err := rows.Scan(&hold, &item, &on, &asked, &status, &seen, &checked, &missed, &state, &due); err != nil {
				return err
			}
			if set == "" && on != NZBUnasked {
				return nil // without providers only that one says what it waits for
			}
			if _, has := out[hold][item]; has {
				return nil
			}
			was := NZBCheck{Set: on, Asked: asked, State: parseNZBState(state), missed: fromMS(missed.Int64)}
			c := NZBCopy{CheckedAt: fromMS(checked), Next: fromMS(due), Why: was.State.Why, missed: was.Second(set), gone: status == RouteGone}
			c.Moved = status == RoutePresent && on != set && !c.missed && set != ""
			if on == set {
				if c.SeenAt = fromMS(seen); !was.State.Whole {
					c.found = fromMS(was.State.Found)
				}
			}
			c.unconfirmed = c.missed && status == RoutePresent || on != set
			if asked != set && (on != set || c.missed) {
				c.Why, c.Next = NZBWhyProviders, time.Time{} // in its turn, which comes before any other
				if on == set {
					c.Why = NZBWhyMissing
				}
			}
			if on == NZBUnasked && (asked != set || c.Why == NZBWhyUnproven) {
				c.Why = NZBWhyUnasked
			}
			if out[hold] == nil {
				out[hold] = map[string]NZBCopy{}
			}
			out[hold][item] = c
			return nil
		}, append(anys(part), set)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

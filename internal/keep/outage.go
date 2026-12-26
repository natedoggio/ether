package keep

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// When a failed copy was confirmed as failed. One from before has no time:
	// it failed long ago. And when the owner last confirmed an account's losses.
	store.Register("keep", failedAtStep, `
ALTER TABLE keep_routes ADD COLUMN failed_at BIGINT;
ALTER TABLE keep_account_reads ADD COLUMN confirmed_at BIGINT NOT NULL DEFAULT 0;
`)
}

// failedAtStep is the keep version that dates a failure. Before it no copy is
// judged failed: many at once could not be told from old ones.
const failedAtStep = 37

// lossWindow is how long a loss or a failure counts for its account's outage
// rule. An older one, and a failure without a time, is on neither side of it.
const lossWindow = 24 * time.Hour

// accountState is what is stored of an account for the rule.
type accountState struct {
	frozen bool
	since  int64 // losses and failures found before it are on neither side
}

// accountState reads it. The time counts back from the freeze while there is
// one, so that a freeze never ends because time passes, and never beyond what
// the owner has confirmed.
func (s *Store) accountState(ctx context.Context, fp string, now time.Time, failures bool) (out accountState, err error) {
	confirmed, args := `0`, []any{fp}
	if failures {
		confirmed, args = `(SELECT COALESCE(MAX(confirmed_at),0) FROM keep_account_reads WHERE account_fp=?)`, append(args, fp)
	}
	var at sql.NullInt64
	var after int64
	err = s.db.QueryRowContext(ctx, `SELECT (SELECT frozen_at FROM keep_account_freezes WHERE account_fp=?),`+confirmed, args...).Scan(&at, &after)
	from := ms(now)
	if after > from {
		after = 0 // from before the clock went back
	}
	if at.Valid {
		out.frozen, from = true, min(from, at.Int64)
	}
	out.since = max(from-lossWindow.Milliseconds(), after+1)
	return out, err
}

// accountReading is what one reading and the stored routes say of an account.
// A torrent counts once, however many copies or provider entries the account
// has of it, and only if the reading says something about it or there is
// evidence against a copy. It is affected when there is and no usable copy
// covers its files: the evidence stands until one is seen.
type accountReading struct {
	tracked, affected int
	answers           bool // it has the authority to say that a copy is lost or failed
	empty             bool // the account lists nothing at all
	accuses           bool // it would write evidence against a copy
	frozen            bool // the account is frozen already
}

// outage reports so many affected torrents at once that the account is not
// believed: a quarter, and of fewer than ten at least three and half of them.
// One that lists nothing at all is not believed about even one, nor is one that is asked for
// each and has none of several.
func (r accountReading) outage() bool {
	if r.empty {
		return r.affected > 0
	}
	if r.tracked < 10 {
		return r.affected >= 3 && 2*r.affected >= r.tracked
	}
	return 4*r.affected >= r.tracked
}

// accountStep is what follows for the account, and what the reading may
// write. Good news it may always write.
type accountStep struct {
	freeze, thaw bool
	first        bool // first evidence: a first miss or failure, and what is open
	second       bool // what decides: a loss or a failure
}

// step is the one rule for an account's freeze. The first reading with
// evidence against a copy in an outage freezes the account: the provider can
// come back in parts, and what it then still leaves out may be too little to
// look like an outage. A freeze ends with an answered reading below the
// threshold. That wipes all first evidence, so its own is not written either.
func (r accountReading) step() accountStep {
	out := r.outage()
	thaw := r.frozen && r.answers && !out
	return accountStep{freeze: out && r.accuses && !r.frozen, thaw: thaw, first: !thaw, second: !out && !r.frozen}
}

// lost reports a copy that is stored as gone or failed, and whether that was
// found since a time. A failed one that is gone since counts from its failure:
// whoever cleans it up loses nothing new.
func (r readRoute) lost(since int64) (lost, recent bool) {
	at := r.gone
	switch {
	case r.known():
		if at = r.failedAt; at.Int64 <= r.seenAt {
			return true, false // an older server's failure, after a sighting it wrote
		}
	case r.status != RouteGone:
		return false, false
	}
	return true, at.Valid && at.Int64 >= since
}

// copyWeight is what stored copies and a reading say of one torrent for the
// outage rule. A copy listed as finished takes back what is said against it;
// one that is on its way, unknown or not listed does not. A copy that a whole
// list leaves out counts before anything proves it gone; where the list proves
// nothing, or is older than the copy, it says nothing.
type copyWeight struct{ tracked, missing, failed bool }

func (r readRoute) weight(l Listing, now time.Time, since int64, newer bool) (w copyWeight) {
	lost, recent := r.lost(since)
	item := l.Items[r.id]
	here := item.Hash == r.hash && !newer
	if lost && !recent || here && item.Status == RoutePresent {
		w.tracked = here && item.Status == RoutePresent
		return w
	}
	cause, _ := r.undecided(now)
	w.failed = r.known() || cause == RouteFailed || here && item.Status == RouteFailed && l.Answered
	silent := l.Asked && l.Uncertain[r.hash] // a list can lack only what it was asked for and did answer
	w.missing = lost && !r.known() || cause == RouteGone || !lost && !here && !newer && l.CanMiss && !silent
	w.tracked = here || w.failed || w.missing
	return w
}

// weigh counts the account's torrents, and the affected ones among them.
func (a ReadStart) weigh(routes []readRoute, l Listing, now time.Time, since int64, holds map[int64]*readHold) (tracked, affected int) {
	torrents := map[int64]copyWeight{}
	for _, r := range routes {
		w, all := r.weight(l, now, since, a.newer(r, now)), torrents[r.hold]
		torrents[r.hold] = copyWeight{all.tracked || w.tracked, all.missing || w.missing, all.failed || w.failed}
	}
	for id, w := range torrents {
		h := holds[id] // set when its recorded copies are not all finished
		switch {
		case !w.tracked:
		case h == nil || h.verdict == copyHeld || !w.failed && !w.missing:
			tracked++
		case h.uncompared:
			// Neither, until the items that may have its files were compared.
		case !w.failed && h.verdict == copyUnsaid:
			tracked++ // that item may be the missing one under a new id
		default:
			tracked++
			affected++
		}
	}
	return tracked, affected
}

// undecided is the first evidence on a copy, which nothing has decided yet, and
// what it would become. A thaw wipes it and the owner's confirmation makes it
// final.
func (r readRoute) undecided(now time.Time) (RouteStatus, int64) {
	switch {
	case r.status != RouteGone && r.first.Valid:
		return RouteGone, r.first.Int64
	case r.status == RoutePresent && r.failing(now):
		return RouteFailed, r.firstFailed.Int64
	}
	return "", 0
}

// frozenSet is what a frozen account waits with: its copies with first
// evidence, those that would be gone and those that would be failed. One whose
// torrent the account's usable copies cover is left out: nothing hangs on it.
// id changes with the freeze, the copies, and what is said of each since when.
type frozenSet struct {
	missing, failed []readRoute
	id              string
}

// torrents counts the torrents of the set by what would be written, each
// number by itself: one with a missing and a failed copy is in both.
func (f frozenSet) torrents() (missing, failed int) {
	count := func(routes []readRoute) int {
		seen := map[int64]bool{}
		for _, r := range routes {
			seen[r.hold] = true
		}
		return len(seen)
	}
	return count(f.missing), count(f.failed)
}

// firstMissed and firstFailed are the routes of an account with first
// evidence, also those of an account that its provider entry has left.
const (
	firstMissed = "account_fp=? AND next_due IS NOT NULL AND status IN ('present','failed') AND first_miss_at IS NOT NULL"
	firstFailed = "account_fp=? AND next_due IS NOT NULL AND status='present' AND first_failed_at IS NOT NULL"
)

// evidenceRoutes is the condition for the routes with first evidence.
func evidenceRoutes(failures bool) string {
	if !failures {
		return firstMissed
	}
	return "account_fp=? AND next_due IS NOT NULL AND status IN ('present','failed') AND (first_miss_at IS NOT NULL OR first_failed_at IS NOT NULL)"
}

// wipeEvidence takes back all first evidence on an account, when a freeze
// ends. Its routes are locked. What is confirmed as failed, also of a copy
// that is gone since, stays. A route on no schedule has its own wiped when it
// is put on one (trackHold).
func (s *Store) wipeEvidence(ctx context.Context, fp string, failures bool) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET misses=0,first_miss_at=NULL WHERE `+firstMissed, fp); err != nil || !failures {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET first_failed_at=NULL,failed_open_at=NULL WHERE `+firstFailed, fp)
	return err
}

func frozenSetSQL(failures bool) string {
	return `SELECT provider_id,hold_id,item_id,'',` + routeEvidence(failures) + ` FROM keep_routes WHERE ` + evidenceRoutes(failures) + ` AND next_due>0 ORDER BY hold_id,provider_id,item_id`
}

// frozenSet reads the set of an account frozen at a time.
func (s *Store) frozenSet(ctx context.Context, fp string, at int64, now time.Time, failures bool) (out frozenSet, err error) {
	var waiting []readRoute
	accused := map[int64]map[string]bool{} // items with evidence, by torrent
	err = s.each(ctx, frozenSetSQL(failures), func(rows *sql.Rows) error {
		r, err := scanReadRoute(rows)
		if cause, _ := r.undecided(now); cause != "" {
			if waiting = append(waiting, r); accused[r.hold] == nil {
				accused[r.hold] = map[string]bool{}
			}
			accused[r.hold][r.id] = true
		}
		return err
	}, fp)
	if err != nil {
		return out, err
	}
	copies, err := s.holdCopies(ctx, ReadStart{fp: fp}, slices.Sorted(maps.Keys(accused)))
	if err != nil {
		return out, err
	}
	covered := map[int64]bool{}
	for id, items := range accused {
		covered[id] = copies[id].coveredWithout(items)
	}
	sum := sha256.New()
	fmt.Fprintln(sum, at)
	for _, r := range waiting {
		if covered[r.hold] {
			continue
		}
		cause, since := r.undecided(now)
		if cause == RouteGone {
			out.missing = append(out.missing, r)
		} else {
			out.failed = append(out.failed, r)
		}
		fmt.Fprintf(sum, "%d %q %q %s %d\n", r.hold, r.provider, r.id, cause, since)
	}
	out.id = hex.EncodeToString(sum.Sum(nil)[:8])
	return out, nil
}

// coveredWithout reports that present copies other than the given items have
// the files of all titles.
func (h holdCopies) coveredWithout(items map[string]bool) bool {
	return len(h.files) > 0 && !slices.ContainsFunc(h.files, func(f boundFile) bool {
		if !f.named() {
			return true
		}
		for id, routes := range h.recorded {
			if !items[id] && slices.ContainsFunc(routes, func(r Route) bool { return r.Status == RoutePresent && r.Selection.Covers(f.Path) }) {
				return false
			}
		}
		return true
	})
}

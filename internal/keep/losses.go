package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// keep_losses has a row for each time a kept title lost its last usable copy: on
// a debrid account, or at the Usenet providers (checks.go), whose account_fp is
// UsenetProvider whichever they are. One of a title is open at most, until the title has a copy
// again, is bound to another torrent or is let go.
//
// Whoever changes what a loss rests on (a reading, the owner's confirmation, a
// binding, a press) says so with changeLosses, which opens rows and makes others
// due. The leader's turn decides what follows and ends them (repair.go).
//
// keep_repairs has one row for each torrent and account it was to be put back to.
// It belongs to no title, job or keep, and outlives them all: how often the
// torrent was sent, when that last began, until when it is not tried again and
// why are read from it alone. It begins anew, but for started, when a reading
// sees the torrent on the account again.
const lossStep = 42

func init() {
	// at 0: lost before the server wrote this down, found_at says when it did. times: which loss of the title
	// this is within LossWindow. due null: it waits for work that is under way.
	// why is what it rests for or, with ended, how it ended. There is no foreign
	// key: it would lock the title after the routes (locks.go). A row says no title
	// key, which a renumbering can change.
	store.Register("keep", lossStep, `
CREATE TABLE keep_losses(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 keep_id INTEGER NOT NULL,
 hold_id INTEGER NOT NULL,
 account_fp TEXT NOT NULL,
 cause TEXT NOT NULL,
 at BIGINT NOT NULL,
 times INTEGER NOT NULL DEFAULT 0,
 due BIGINT,
 ended BIGINT,
 why TEXT NOT NULL DEFAULT '',
 found_at BIGINT NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX keep_losses_open ON keep_losses(keep_id) WHERE ended IS NULL;
CREATE INDEX keep_losses_hold ON keep_losses(hold_id) WHERE ended IS NULL;
CREATE INDEX keep_losses_due ON keep_losses(due) WHERE ended IS NULL;
CREATE INDEX keep_losses_keep ON keep_losses(keep_id,at);
CREATE INDEX keep_losses_ended ON keep_losses(ended) WHERE ended IS NOT NULL;
CREATE TABLE keep_repairs(
 content_key TEXT NOT NULL,
 account_fp TEXT NOT NULL,
 sends INTEGER NOT NULL DEFAULT 0,
 started BIGINT NOT NULL,
 until BIGINT NOT NULL DEFAULT 0,
 outcome TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(content_key,account_fp)
);
CREATE INDEX keep_repairs_started ON keep_repairs(account_fp,started);
`)
}

// What became of the last copy.
const (
	lossGone   = "gone"
	lossFailed = "failed"
	// lossArticles: articles of its NZB are at no provider. Only another release
	// helps, and like a torrent that is gone it counts for a repeated loss.
	lossArticles = "articles"
)

// Another one, lossRefused, is of no account (refused.go).

// What an open loss rests for (keep_losses.why), and how one ended.
const (
	lossFailedCopy = "failed"            // its copy failed: only another release would help
	lossNoArticles = NZBIncomplete       // so did that of an NZB
	lossUncached   = "not-cached"        // a service without items has it no more: nothing can put it back there
	lossNoAccount  = "no-account"        // the account it was lost on is not in use
	lossFrozen     = "frozen"            // that account is not believed for now
	lossRenumbered = "renumbered"        // the copy is another episode's
	lossPick       = "pick"              // a release was picked, and it waits for a person
	lossNotWanted  = "not-wanted"        // nobody wants it any more
	lossAutoOff    = "auto-off"          // its show does nothing by itself
	lossAddsOff    = "adds-off"          // that account takes no adds
	lossBlocked    = "blocked"           // a block or a pin of the title is against the release
	lossOlder      = "older-server"      // a live server does not know losses yet
	lossAddOpen    = "add-open"          // an earlier add of the title is not settled
	lossSent       = "sent-twice"        // the account cannot prove that it did not arrive
	lossGivenUp    = "given-up"          // the torrent cannot be had, for now
	lossUnfit      = "unfit"             // the torrent has nothing for the title
	lossWait       = "account-wait"      // the account can take nothing for now, or named a time
	lossWaitLong   = "account-wait-long" // so for more than a day after the loss; shown as the other
	lossDaily      = "once-a-day"        // it has had its try for the day
	lossItsTurn    = "its-turn"          // an older server's: it is put back now
	lossAnother    = "another"           // it goes on with another release (anotherSQL)
	lossBack       = "back"              // the title has a copy
	lossReplaced   = "replaced"          // it is bound to another torrent
	lossLetGo      = "let-go"            // nobody keeps it any more
)

// waitsForRoomSQL is whether a loss waits for its account.
const waitsForRoomSQL = `why IN ('` + lossWait + `','` + lossWaitLong + `')`

// What a loss waits for whose turn comes when a job has ended. No row says so:
// it is read from the jobs (titleLosses).
const (
	lossWithPack = "with-pack" // another title of the torrent leads its repair
	lossSearch   = "search"    // the title has a job of its own that goes on
)

// lossNeedSQL is what the open loss of the title of a binding b gives the owner
// to see to: that it is one of many, or that nothing puts the copy back. What has
// failed or is blocked rests only if a person chose the release, and waits for one. A
// title that waits for an account for long says so as any that waits does.
var lossNeedSQL = `COALESCE((SELECT CASE WHEN l.cause IN ('gone','articles') AND l.times>=` + strconv.Itoa(RepeatedLosses) + ` THEN 'removed-repeatedly' WHEN l.why='` + lossWaitLong + `' THEN '` + string(JobWaitedTooLong) + `' WHEN l.why IN ('no-account','sent-twice','given-up','unfit','failed','blocked','` + lossUncached + `','` + lossNoArticles + `') THEN 'gone-from-account' END
 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.why<>'back'),'')`

// anotherSQL is whether the title of a binding b has lost its copy for good and is
// to get another release: for all that finds one it is a title without a copy.
const anotherSQL = `EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.why='` + lossAnother + `')`

// lossRoute is a stored copy. used: its account is in use now.
type lossRoute struct {
	readRoute
	account   string
	selection Selection
	used      bool
}

// lossOf is the one rule for whether a title bound to file has lost it, by the
// stored copies of its torrent, once a reading or the owner has decided about
// one: no usable copy on an account in use has the file, none is on its way, and
// one that had it is gone or failed for certain. The loss is that of the copy
// that went last. A copy that had failed and is gone since did not go again. A
// copy on an account that is not in use neither covers a title nor is one of its
// losses. That of an NZB is on whichever Usenet providers there are.
func lossOf(file string, routes []lossRoute) (has bool, cause, account string) {
	var last int64
	for _, r := range routes {
		if !r.used || !r.selection.Covers(file) {
			continue
		}
		c, at := "", int64(0)
		switch {
		case r.status == RoutePresent || r.status == RouteCached:
			return true, "", ""
		case r.status == RoutePending:
			return false, "", ""
		case r.known():
			c, at = lossFailed, r.failedAt.Int64
		case r.status == RouteGone:
			if c, at = lossGone, r.gone.Int64; r.provider == UsenetProvider {
				c = lossArticles
			}
		}
		if c != "" && (cause == "" || at > last) {
			cause, account, last = c, r.account, at
		}
	}
	return false, cause, account
}

// usedNow has the account of each provider in use; nil if the configuration is
// not known, and then every account counts as one.
func (s *Store) usedNow(ctx context.Context) (map[string]string, error) {
	configured, ok := s.configuredNow()
	if !ok {
		return nil, nil
	}
	return s.accountsNow(ctx, Evidence{Configured: configured}, "")
}

// configuredNow has the credential of each provider in use, if they are known.
func (s *Store) configuredNow() (map[string]string, bool) {
	if m := s.listMarks(); m != nil {
		return m.accounts.Configured, m.on // read before the transaction
	}
	a, ok := s.listAccounts()
	return a.Configured, ok
}

// frozenNow are the frozen accounts in use (freezes). One that is not in use
// rests no loss: nothing would end that.
func (s *Store) frozenNow(ctx context.Context) (map[string]bool, error) {
	configured, ok := s.configuredNow()
	if !ok {
		configured = nil
	}
	found, err := s.freezes(ctx, configured)
	out := map[string]bool{}
	for _, f := range found {
		out[f.account] = true
	}
	return out, err
}

// lossRoutes reads the stored copies of holds.
func (s *Store) lossRoutes(ctx context.Context, holds []int64) (map[int64][]lossRoute, error) {
	if len(holds) == 0 {
		return nil, nil
	}
	now, err := s.usedNow(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int64][]lossRoute{}
	for part := range slices.Chunk(holds, 256) {
		if err := s.each(ctx, `SELECT provider_id,hold_id,item_id,account_fp,selection,`+routeEvidence(true)+` FROM keep_routes WHERE hold_id IN (`+marks(len(part))+`) ORDER BY hold_id,provider_id,account_fp,item_id`, func(rows *sql.Rows) error {
			var r lossRoute
			var selection string
			err := rows.Scan(&r.provider, &r.hold, &r.id, &r.account, &selection, &r.status, &r.updated, &r.misses, &r.first, &r.gone, &r.seenAt, &r.firstFailed, &r.open, &r.failedAt)
			if err == nil {
				err = json.Unmarshal([]byte(selection), &r.selection)
			}
			if r.used = now == nil || now[r.provider] == r.account; r.provider == UsenetProvider {
				r.used, r.account = now == nil || now[r.provider] != "", UsenetProvider
			}
			out[r.hold] = append(out[r.hold], r)
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) lossesKnown(ctx context.Context) (bool, error) {
	return s.applied(ctx, "keep", failedAtStep, lossStep)
}

// openLoss is an open row of keep_losses. at is zero for one from before, found is
// not. due is -1 while it waits for work.
type openLoss struct {
	id, keep, hold int64
	account, cause string
	at, found      int64
	times          int
	due            int64
	why            string
}

// openLosses reads the open rows where selects, by ID.
func (s *Store) openLosses(ctx context.Context, where string, args ...any) (out []openLoss, err error) {
	return out, s.each(ctx, `SELECT id,keep_id,hold_id,account_fp,cause,at,found_at,times,COALESCE(due,-1),why FROM keep_losses WHERE ended IS NULL AND `+where+` ORDER BY id`, func(rows *sql.Rows) error {
		var l openLoss
		err := rows.Scan(&l.id, &l.keep, &l.hold, &l.account, &l.cause, &l.at, &l.found, &l.times, &l.due, &l.why)
		out = append(out, l)
		return err
	}, args...)
}

// lossChange is what a transaction changes for losses: the stored copies of
// holds were decided about at a time (zero: a loss from before), or what the
// losses rest on that where selects.
type lossChange struct {
	holds []int64
	at    time.Time
	where string
	args  []any
}

// changeLosses opens a row for each title of the holds that has lost its file
// by the routes as they are stored now, has the turn end that of a title that has
// one again, and makes those due that where selects. A title that is bound to
// another torrent, or that had its file again and lost it once more, gets a new
// row in place of the old one. A loss from before is none while its account is
// frozen; the walk that finds them starts again after a thaw.
//
// All rows a transaction can change are locked here, once and by ID, before the
// first is written. The caller has locked the holds, so the titles bound to them
// stay the same.
func (s *Store) changeLosses(ctx context.Context, c lossChange) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok || len(c.holds) == 0 && c.where == "" {
		return err
	}
	held, err := s.heldOf(ctx, c.holds)
	if err != nil {
		return err
	}
	files, err := s.boundFiles(ctx, held...)
	if err != nil {
		return err
	}
	routes, err := s.lossRoutes(ctx, held)
	if err != nil {
		return err
	}
	var keeps []int64
	for _, hold := range held {
		for _, f := range files[hold] {
			keeps = append(keeps, f.keep)
		}
	}
	ids := map[int64]bool{}
	note := func(where string, args ...any) error {
		found, err := s.readIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND (`+where+`)`, args...)
		for _, id := range found {
			ids[id] = true
		}
		return err
	}
	for part := range slices.Chunk(keeps, 256) {
		if err := note(`keep_id IN (`+marks(len(part))+`)`, anys(part)...); err != nil {
			return err
		}
	}
	wake := map[int64]bool{}
	if c.where != "" {
		found, err := s.readIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND (`+c.where+`)`, c.args...)
		if err != nil {
			return err
		}
		for _, id := range found {
			ids[id], wake[id] = true, true
		}
	}
	if len(held) == 0 && len(ids) == 0 {
		return nil
	}
	open := map[int64]openLoss{}
	for part := range slices.Chunk(slices.Sorted(maps.Keys(ids)), 256) {
		in := `id IN (` + marks(len(part)) + `)`
		if _, err := s.lockIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND `+in, anys(part)...); err != nil {
			return err
		}
		rows, err := s.openLosses(ctx, in, anys(part)...)
		if err != nil {
			return err
		}
		for _, l := range rows {
			open[l.keep] = l
		}
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	frozen := map[string]bool{}
	if c.at.IsZero() && len(held) > 0 {
		if frozen, err = s.frozenNow(ctx); err != nil {
			return err
		}
	}
	end := func(l openLoss, why string) error {
		_, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET ended=?,due=NULL,why=? WHERE id=?`, ms(now), why, l.id)
		return err
	}
	for _, hold := range held {
		for _, f := range files[hold] {
			has, cause, account := lossOf(f.Path, routes[hold])
			l, is := open[f.keep]
			same := is && l.hold == hold
			switch {
			case same && !l.endsByRoute():
				continue // what the accounts say changes nothing for it
			case has && is: // the turn ends it
				if l.why != lossBack {
					if _, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET due=0,why=? WHERE id=?`, lossBack, l.id); err != nil {
						return err
					}
				}
				delete(wake, l.id)
				s.touchKeep(f.keep)
				continue
			case same && l.why != lossBack:
				continue // it goes on, or a copy is on its way
			case cause == "" && (!is || same):
				continue
			case is:
				why := lossReplaced
				if same {
					why = lossBack
				}
				if err := end(l, why); err != nil {
					return err
				}
				delete(wake, l.id)
			}
			s.touchKeep(f.keep)
			if cause == "" || frozen[account] {
				continue
			}
			if err := s.openLoss(ctx, openLoss{keep: f.keep, hold: hold, account: account, cause: cause, at: ms(c.at)}, now); err != nil {
				return err
			}
		}
	}
	for part := range slices.Chunk(slices.Sorted(maps.Keys(wake)), 256) {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET due=0,why=CASE WHEN why IN ('back','another') THEN why ELSE '' END WHERE ended IS NULL AND id IN (`+marks(len(part))+`)`, anys(part)...); err != nil {
			return err
		}
	}
	return nil
}

// thawed selects the losses that waited for an account to be believed again.
const thawed = `account_fp=? AND why='` + lossFrozen + `'`

// openLoss writes a new row, due now, with which loss of the title this is. It was found
// now, unless l says when.
func (s *Store) openLoss(ctx context.Context, l openLoss, now time.Time) error {
	if (l.cause == lossGone || l.cause == lossArticles) && l.at != 0 {
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)+1 FROM keep_losses WHERE keep_id=? AND cause IN ('gone','articles') AND at>? AND at<=?`, l.keep, ms(now.Add(-LossWindow)), ms(now)).Scan(&l.times); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,found_at,due) VALUES(?,?,?,?,?,?,?,0) ON CONFLICT DO NOTHING`, l.keep, l.hold, l.account, l.cause, l.at, l.times, cmp.Or(l.found, ms(now)))
	return err
}

// AnyLost reports whether any title has a loss that is open: without one there is
// nothing to look up.
func (s *Store) AnyLost(ctx context.Context) (any bool, err error) {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return false, err
	}
	err = s.db.QueryRowContext(ctx, anyLostSQL).Scan(&any)
	return any, err
}

const (
	anyLostSQL = `SELECT EXISTS(SELECT 1 FROM keep_losses WHERE ended IS NULL)`
	// repairedSQL selects the records of an account that hold something against a
	// torrent which no title misses there any more.
	repairedSQL = `SELECT h.id,p.content_key FROM keep_repairs p JOIN keep_holds h ON h.protocol='torrent' AND h.content_key=p.content_key
 WHERE p.account_fp=? AND (p.sends>0 OR p.until>0 OR p.outcome<>'') AND NOT EXISTS(SELECT 1 FROM keep_losses l WHERE l.hold_id=h.id AND l.account_fp=p.account_fp AND l.ended IS NULL AND l.why<>'back') ORDER BY p.content_key`
)

// thereAgain has the records of torrents that a reading saw on its account begin
// anew: what was sent has arrived. While a title still misses its file there the
// reading has seen another item, or one of another size, which says nothing about
// what was sent for that title: all stays as it was. When the torrent was last
// begun stays in any case: the account had that repair.
func (s *Store) thereAgain(ctx context.Context, account string, seen map[int64]bool) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok || len(seen) == 0 {
		return err
	}
	var again []string
	if err := s.each(ctx, repairedSQL, func(rows *sql.Rows) error {
		var hold int64
		var content string
		err := rows.Scan(&hold, &content)
		if seen[hold] {
			again = append(again, content)
		}
		return err
	}, account); err != nil || len(again) == 0 {
		return err
	}
	if err := s.lockLeader(ctx); err != nil {
		return err
	}
	for _, content := range again {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_repairs SET sends=0,until=0,outcome='' WHERE content_key=? AND account_fp=?`, content, account); err != nil {
			return err
		}
	}
	return nil
}

// heldOf are the holds there are among ids, in order.
func (s *Store) heldOf(ctx context.Context, ids []int64) (out []int64, err error) {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	for part := range slices.Chunk(slices.Compact(ids), 256) {
		found, err := s.readIDs(ctx, `SELECT id FROM keep_holds WHERE id IN (`+marks(len(part))+`) ORDER BY id`, anys(part)...)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

// lookAgain makes the losses of keeps due, whatever they rest or wait for.
func (s *Store) lookAgain(ctx context.Context, keeps ...int64) error {
	if len(keeps) == 0 {
		return nil
	}
	return s.changeLosses(ctx, lossChange{where: `keep_id IN (` + marks(len(keeps)) + `)`, args: anys(keeps)})
}

// lockLosses locks the open losses a publication can make due: those of its
// titles, those of the torrents, and those of the titles bound to them, which can be
// of the torrent they had before.
func (s *Store) lockLosses(ctx context.Context, contents []string, keeps ...int64) error {
	if store.DialectOf(s.pool) != store.Postgres {
		return nil
	}
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return err
	}
	in, args := ` IN (`+marks(len(contents))+`)`, anys(contents)
	_, err := s.lockIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND (keep_id IN (`+marks(len(keeps))+`) OR hold_id IN (SELECT id FROM keep_holds WHERE protocol='torrent' AND content_key`+in+`)
 OR keep_id IN (SELECT b.keep_id FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE h.protocol='torrent' AND h.content_key`+in+`))`, slices.Concat(anys(keeps), args, args)...)
	return err
}

// endLosses ends the open losses of keeps that end.
func (s *Store) endLosses(ctx context.Context, keeps []int64) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	ids, err := s.lockIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND keep_id IN (`+marks(len(keeps))+`)`, anys(keeps)...)
	if err != nil {
		return err
	}
	for part := range slices.Chunk(ids, 256) {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET ended=?,why=? WHERE id IN (`+marks(len(part))+`)`, append([]any{ms(now), lossLetGo}, anys(part)...)...); err != nil {
			return err
		}
	}
	return nil
}

const (
	pruneLossesSQL  = `DELETE FROM keep_losses WHERE id IN (SELECT id FROM keep_losses WHERE ended IS NOT NULL AND ended<=? ORDER BY ended LIMIT ?)`
	pruneRepairsSQL = `DELETE FROM keep_repairs WHERE started<=? AND until<=? AND NOT EXISTS(SELECT 1 FROM keep_holds h JOIN keep_losses l ON l.hold_id=h.id AND l.ended IS NULL WHERE h.protocol='torrent' AND h.content_key=keep_repairs.content_key AND l.account_fp=keep_repairs.account_fp)`
)

// pruneLosses deletes a portion of the losses that nothing counts any more.
func (s *Store) pruneLosses(ctx context.Context, now time.Time) (int64, error) {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return 0, err
	}
	return changedRows(s.db.ExecContext(ctx, pruneLossesSQL, ms(now.Add(-LossWindow)), historyPrune))
}

// pruneRepairs deletes the records of torrents that nothing counts any more, all at
// once: there are no more than losses in the window. It takes the leadership first
// (locks.go).
func (s *Store) pruneRepairs(ctx context.Context, now time.Time) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return err
	}
	if err := s.lockLeader(ctx); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, pruneRepairsSQL, ms(now.Add(-LossWindow)), ms(now))
	return err
}

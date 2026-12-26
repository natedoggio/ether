package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A copy is refused while a block that a person set covers it, for its title or for all
// (RepairEnv.Refused, the one rule). Nothing of it is deleted. The title has a loss of its
// own cause then, whatever its accounts say: they still have the copy. So no reading ends
// that loss. It ends when the title is bound to another copy or the block is gone, and
// what follows is what follows for every loss (repair.go): its season or a job of its own
// gets it another release, at the pace that its sources and the accounts take.
//
// The leader's turn alone opens and ends these losses, in one pass over what is kept
// (CompareRefused): when a term starts, and after every change of what persons block. A
// block and its lifting are never written down here, so a pass that was cut off, or that
// another leader goes on with, only has to begin again.

// refusedStep gives a binding the time a person chose its copy, with the hold it counts
// for (chosen_hold): a server that does not know the columns writes only the hold. -1 is a
// row from before: a pick was made when it was bound then (chosenSQL).
const refusedStep = searchesStep

// RefusedStep is the version of Keep's schema a server has to know before the leader
// compares the blocks: an older one would end the losses.
const RefusedStep = refusedStep

const refusedColumns = `
ALTER TABLE keep_bindings ADD COLUMN chosen_hold BIGINT NOT NULL DEFAULT -1;
ALTER TABLE keep_bindings ADD COLUMN chosen_at BIGINT NOT NULL DEFAULT 0;`

const (
	// lossRefused is the cause of the loss of a refused copy, why its release is not put
	// back, and how a loss of another cause ended that it took the place of. It stands
	// for the account too: these losses are of none.
	lossRefused = "refused"
	lossAllowed = "refusal-lifted" // how it ended with the block
)

// refusedSQL is whether the copy of a binding b is refused, as far as the leader wrote it.
const refusedSQL = `EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.hold_id=b.hold_id AND l.ended IS NULL AND l.cause='` + lossRefused + `')`

// chosenSQL is when a person chose the copy h of a binding b, 0 if nobody did. An import
// chooses nothing.
const chosenSQL = `CASE WHEN b.chosen_hold=h.id THEN b.chosen_at WHEN b.chosen_hold<0 AND b.bound_by='` + string(BoundByPick) + `' THEN b.bound_at ELSE 0 END`

// endsByRoute reports whether the loss is over once an account has the copy again. A
// server that does not know refused copies can have written that of one of them.
func (l openLoss) endsByRoute() bool { return l.cause != lossRefused }

// keptCopy is the copy of a binding, as the comparison reads it.
type keptCopy struct {
	keep, hold        int64
	title             core.RatingKey
	release           string
	protocol, content string
	name, story       string
	size              int64
	chosenAt          int64    // by a person (chosenSQL)
	loss              openLoss // the open one; id 0: none
}

// refused reports whether its loss says that it is.
func (c keptCopy) refused() bool {
	return c.loss.id != 0 && c.loss.cause == lossRefused && c.loss.hold == c.hold
}

// chosen is when a person chose the copy, zero if nobody did.
func (c keptCopy) chosen() time.Time { return fromMS(c.chosenAt) }

// asRelease is the copy as its blocks may name it.
func (c keptCopy) asRelease() core.Release {
	r := core.Release{ID: c.release, Protocol: c.protocol, Name: c.name, Size: c.size}
	if c.protocol == UsenetProtocol {
		r.ContentID = c.content
	} else {
		r.InfoHash = strings.ToLower(c.content)
	}
	if c.title.Kind() == core.KindEpisode { // a block of one goes by its number, whatever the torrent has besides
		about := parseStory("", c.story)
		if about.Episode == 0 && !c.title.Allocated() {
			about.Season, about.Episode = c.title.Season(), c.title.Episode()
		}
		if about.Episode > 0 {
			r.Target = &core.ReleaseTarget{Season: about.Season, Episode: about.Episode}
		}
	}
	return r
}

// copiesOf reads copies of bindings b whose hold is the one that hold says.
func (s *Store) copiesOf(ctx context.Context, hold, where string, args ...any) (all []keptCopy, err error) {
	return all, s.each(ctx, `SELECT b.keep_id,b.title_key,h.id,b.release_id,h.protocol,h.content_key,COALESCE(NULLIF(CASE WHEN b.named_hold=h.id THEN b.release_name ELSE '' END,''),h.name),b.story_number,h.size,`+chosenSQL+`,
 COALESCE(l.id,0),COALESCE(l.hold_id,0),COALESCE(l.cause,''),COALESCE(l.why,''),COALESCE(l.found_at,0)
 FROM keep_bindings b JOIN keep_holds h ON h.id=`+hold+` LEFT JOIN keep_losses l ON l.keep_id=b.keep_id AND l.ended IS NULL WHERE `+where+` ORDER BY b.keep_id`, func(rows *sql.Rows) error {
		var c keptCopy
		err := rows.Scan(&c.keep, &c.title, &c.hold, &c.release, &c.protocol, &c.content, &c.name, &c.story, &c.size, &c.chosenAt,
			&c.loss.id, &c.loss.hold, &c.loss.cause, &c.loss.why, &c.loss.found)
		all = append(all, c)
		return err
	}, args...)
}

func (s *Store) keptCopies(ctx context.Context, where string, args ...any) ([]keptCopy, error) {
	return s.copiesOf(ctx, `b.hold_id`, where, args...)
}

// misjudged are the copies whose losses say something else than the blocks do now.
func (s *Store) misjudged(ctx context.Context, where string, args ...any) (out []keptCopy, err error) {
	all, err := s.keptCopies(ctx, where, args...)
	if err != nil {
		return nil, err
	}
	for _, c := range all {
		if c.refused() != s.changes.repairs.Refused(c.title, c.asRelease(), c.chosen()) {
			out = append(out, c)
		}
	}
	return out, nil
}

// CompareRefused is one step of the pass over what is kept, after a keep: it opens the
// losses of the copies that are refused by now and ends those of the ones that are not any
// more. It returns the keep to go on after, and more false at the end.
func (s *Store) CompareRefused(ctx context.Context, after int64) (next int64, more bool, err error) {
	if ok, err := s.applied(ctx, "keep", lossStep, upgradeStep, renumberStep, refusedStep); err != nil || !ok || s.changes.repairs.Refused == nil {
		return after, false, err
	}
	switch err := s.db.QueryRowContext(ctx, lossPageEnd, after, lossPage-1).Scan(&next); {
	case errors.Is(err, sql.ErrNoRows):
		next = 1<<63 - 1
	case err != nil:
		return after, false, err
	default:
		more = true
	}
	found, err := s.misjudged(ctx, `b.keep_id>? AND b.keep_id<=?`, after, next)
	if err != nil {
		return after, false, err
	}
	for part := range slices.Chunk(found, 256) {
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error { return s.WithTx(tx).judge(ctx, part) }); err != nil {
			return after, false, err
		}
	}
	return next, more, nil
}

// judge writes for copies what the blocks say of them now.
func (s *Store) judge(ctx context.Context, copies []keptCopy) error {
	keeps, held := map[int64]bool{}, map[int64]bool{}
	for _, c := range copies {
		keeps[c.keep], held[c.hold] = true, true
	}
	ids, holds := slices.Sorted(maps.Keys(keeps)), slices.Sorted(maps.Keys(held))
	in, args := `b.keep_id IN (`+marks(len(ids))+`)`, anys(ids)
	// The titles, what they are bound to, and the losses of all that is bound to the same:
	// what the accounts have is looked at below (locks.go).
	if err := s.lockKeeps(ctx, ids); err != nil {
		return err
	}
	if _, err := s.lockIDs(ctx, `SELECT id FROM keep_jobs WHERE keep_id IN (`+marks(len(ids))+`) AND status IN ('queued','running','waiting','failed')`, anys(ids)...); err != nil {
		return err
	}
	if _, err := s.lockIDs(ctx, `SELECT b.keep_id AS id FROM keep_bindings b WHERE `+in, args...); err != nil {
		return err
	}
	if err := s.lockHolds(ctx, holds...); err != nil {
		return err
	}
	if _, err := s.lockIDs(ctx, `SELECT id FROM keep_losses WHERE ended IS NULL AND (keep_id IN (`+marks(len(ids))+`) OR keep_id IN (SELECT keep_id FROM keep_bindings WHERE hold_id IN (`+marks(len(holds))+`)))`, append(anys(ids), anys(holds)...)...); err != nil {
		return err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	copies, err = s.misjudged(ctx, in, args...)
	if err != nil || len(copies) == 0 {
		return err
	}
	var events []HistoryEvent
	var keys []string
	var again, lifted []int64
	ids = ids[:0]
	for _, c := range copies {
		if !held[c.hold] {
			continue // it has another since; the next pass sees it
		}
		event, ended := EventRefused, lossRefused
		if c.refused() {
			event, ended = EventRefusalLifted, lossAllowed
			again, lifted = append(again, c.hold), append(lifted, c.keep)
		}
		if c.loss.id != 0 {
			if _, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET ended=?,due=NULL,why=? WHERE id=?`, ms(now), ended, c.loss.id); err != nil {
				return err
			}
		}
		if event == EventRefused {
			// A copy that was missed already is missed since then: the job for that goes on, and
			// ends with this loss (liftedSQL).
			if err := s.openLoss(ctx, openLoss{keep: c.keep, hold: c.hold, account: lossRefused, cause: lossRefused, at: ms(now), found: c.loss.found}, now); err != nil {
				return err
			}
			if c.loss.id != 0 && c.loss.why == lossAnother { // what gets it one goes on
				if _, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET why=? WHERE keep_id=? AND ended IS NULL`, lossAnother, c.keep); err != nil {
					return err
				}
			}
		}
		ids, keys = append(ids, c.keep), append(keys, EvidenceKeep(c.keep))
		events = append(events, HistoryEvent{Title: c.title, Keep: c.keep, Event: event, Name: c.name, Size: c.size})
	}
	if len(ids) == 0 {
		return nil
	}
	// What an account lost meanwhile is a loss of its own from now on.
	if err := s.changeLosses(ctx, lossChange{holds: again}); err != nil {
		return err
	}
	// The work for another copy ends with the block, and so does what it said. An add of it
	// that is open is followed to its end, as after an Unkeep: its item is nobody's.
	if len(lifted) > 0 {
		ended, err := s.endJobs(ctx, `keep_id IN (`+marks(len(lifted))+`) AND `+liftedSQL, anys(lifted)...)
		if err != nil {
			return err
		}
		if _, err := s.byIDs(ctx, `UPDATE keep_jobs SET updated_at=?,reason='`+lossAllowed+`' WHERE kind='`+string(JobSeason)+`' AND id`, ended); err != nil {
			return err
		}
	}
	if err := s.refreshNeeds(ctx, ` WHERE b.keep_id IN (`+marks(len(ids))+`)`, anys(ids)...); err != nil {
		return err
	}
	if err := s.evidence(ctx, s.db, keys...); err != nil {
		return err
	}
	return s.record(ctx, now, events...)
}

// liftedSQL is whether a job was only there because its title's copy was refused, which it
// is no more: it began while the title missed that copy, and now it misses nothing.
// Not a pick, for a person wants that release, and no upgrade.
const liftedSQL = `keep_jobs.reason<>'` + ReasonPicked + `' AND keep_jobs.kind<>'` + string(JobUpgrade) + `' AND EXISTS(SELECT 1 FROM keep_losses l JOIN keep_bindings b ON b.keep_id=l.keep_id AND b.hold_id=l.hold_id
 WHERE l.keep_id=keep_jobs.keep_id AND l.why='` + lossAllowed + `' AND l.ended>=keep_jobs.created_at AND l.found_at<=keep_jobs.created_at)
 AND NOT EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=keep_jobs.keep_id AND l.ended IS NULL)`

// Refusals are what persons refuse some titles, as Keep has to ask it, with what it knows
// of their copies.
//
// Covers is the one question for whatever offers a title a release, sends or selects one
// for it: a search, a season, a feed, a torrent that is held already, a repair, an import
// (TestWhoAsksForBlocks has them all). Who binds a copy asks it once more, under the locks
// (refusesChoice), for a block that came in between.
type Refusals struct {
	refused func(core.RatingKey, core.Release, time.Time) bool
	copies  map[core.RatingKey][]keptCopy
}

// Refusals reads what the titles have now.
func (s *Store) Refusals(ctx context.Context, titles ...core.RatingKey) (Refusals, error) {
	r := Refusals{refused: s.changes.repairs.Refused, copies: map[core.RatingKey][]keptCopy{}}
	if ok, err := s.applied(ctx, "keep", lossStep, upgradeStep, renumberStep, refusedStep); err != nil || !ok {
		return r, err
	}
	for part := range slices.Chunk(slices.Compact(slices.Sorted(slices.Values(titles))), 256) {
		had, err := s.keptCopies(ctx, `b.title_key IN (`+marks(len(part))+`)`, anys(part)...)
		if err != nil {
			return r, err
		}
		for _, c := range had {
			r.copies[c.title] = append(r.copies[c.title], c)
		}
	}
	return r, nil
}

// Covers reports whether a person refuses title key what rel holds. Somebody chose it for
// the row keep at chosen, zero if nobody did. A block from before can know no more than what
// the copy of the row was called: its torrent is refused the row under any other name too.
func (r Refusals) Covers(keep int64, key core.RatingKey, rel core.Release, chosen time.Time) bool {
	if r.refused == nil {
		return false
	}
	chosen = r.chosen(keep, key, rel, chosen)
	content := contentOf(rel)
	return r.refused(key, rel, chosen) || content != "" && slices.ContainsFunc(r.copies[key], func(c keptCopy) bool {
		return c.keep == keep && strings.EqualFold(c.content, content) && r.refused(key, c.asRelease(), chosen)
	})
}

// chosen is when a person chose what rel holds for the row keep, which said so at chosen or
// before. The copy that it has was chosen when it first was, however it comes back.
func (r Refusals) chosen(keep int64, key core.RatingKey, rel core.Release, chosen time.Time) time.Time {
	content := contentOf(rel)
	for _, c := range r.copies[key] {
		if at := c.chosen(); c.keep == keep && strings.EqualFold(c.content, content) && at.After(chosen) {
			chosen = at
		}
	}
	return chosen
}

// stays reports whether the binding b would take the place of a copy that is refused no
// more, which the leader has not written yet: the title keeps it. What a person picks goes
// on. The jobs end when it is written (judge).
func (r Refusals) stays(b Binding) bool {
	return r.refused != nil && b.ChosenAt.IsZero() && slices.ContainsFunc(r.copies[b.TitleKey], func(c keptCopy) bool {
		return c.keep == b.KeepID && c.hold != b.HoldID && c.refused() && !r.refused(c.title, c.asRelease(), c.chosen())
	})
}

// of is rel for the episode that about is, where it does not say one itself: a pack, or
// what a feed brings.
func (about Story) of(rel core.Release) core.Release {
	if about.Episode > 0 && (rel.Target == nil || rel.Target.Episode == 0) {
		target := core.ReleaseTarget{}
		if rel.Target != nil {
			target = *rel.Target
		}
		target.Season, target.Episode = about.Season, about.Episode
		rel.Target = &target
	}
	return rel
}

// contentOf is what a hold calls what rel holds, "" if that is not known.
func contentOf(rel core.Release) string {
	if hash := rel.TorrentInfoHash(); hash != "" {
		return hash
	}
	return cmp.Or(rel.ContentID, string(vault.KeyOf(rel)))
}

// refusesChoice is asked under the locks by whoever binds a title to a copy: whether a
// person refuses it now, or the one that the title has is to stay, and when one chose it, 0
// if nobody did.
func (s *Store) refusesChoice(ctx context.Context, b Binding) (no bool, chosen int64, err error) {
	r, err := s.Refusals(ctx, b.TitleKey)
	if err != nil {
		return false, 0, err
	}
	h, err := s.Hold(ctx, b.HoldID)
	if err != nil {
		return false, 0, err
	}
	rel := b.release(h)
	return r.Covers(b.KeepID, b.TitleKey, rel, b.ChosenAt) || r.stays(b), ms(r.chosen(b.KeepID, b.TitleKey, rel, b.ChosenAt)), nil
}

// release is the copy that b binds its title to, as its blocks may name it.
func (b Binding) release(h Hold) core.Release {
	return keptCopy{title: b.TitleKey, release: b.ReleaseID, protocol: h.Protocol, content: h.ContentKey, name: h.Name, story: b.Story.number(), size: h.Size}.asRelease()
}

// formerAllowed are those of the first rows ids that may have their former copy now, as for any
// other binding: nobody refuses it, and neither a strict pin nor what Ether found of it bars it
// (RepairEnv.Bars), unless a person picked it. Nobody asked while the row was bound to nothing.
func (s *Store) formerAllowed(ctx context.Context, back map[int64]formerCopy, ids []int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	for _, id := range ids {
		out[id] = true
	}
	if ok, err := s.applied(ctx, "keep", refusedStep); err != nil || !ok {
		return out, err
	}
	was, err := s.copiesOf(ctx, `b.named_hold`, `b.keep_id IN (`+marks(len(ids))+`)`, anys(ids)...)
	if err != nil {
		return nil, err
	}
	var titles []core.RatingKey
	for _, c := range was {
		titles = append(titles, c.title)
	}
	r, err := s.Refusals(ctx, titles...)
	if err != nil {
		return nil, err
	}
	for _, c := range was {
		rel, bars := c.asRelease(), s.changes.repairs.Bars
		out[c.keep] = !r.Covers(c.keep, c.title, rel, c.chosen()) && (c.chosenAt != 0 || bars == nil || !bars(c.title, rel))
	}
	return out, nil
}

// allowAgain ends the losses of titles that are bound to their refused copy again: it is
// refused no more (refusesChoice).
func (s *Store) allowAgain(ctx context.Context, hold int64, at time.Time, keeps ...int64) error {
	if ok, err := s.lossesKnown(ctx); err != nil || !ok {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE keep_losses SET ended=?,due=NULL,why='`+lossAllowed+`' WHERE hold_id=? AND ended IS NULL AND cause='`+lossRefused+`' AND keep_id IN (`+marks(len(keeps))+`)`, append([]any{ms(at), hold}, anys(keeps)...)...)
	return err
}

// pinBlocked reports whether the strict pin of a title chooses nothing now, because its
// release is blocked for the title.
func (s *Store) pinBlocked(key core.RatingKey) bool {
	env := s.changes.repairs
	return env.PinBlocked != nil && env.PinBlocked(key)
}

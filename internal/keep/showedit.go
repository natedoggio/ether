package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A show is kept by the household, with what any of its people wants of it
// (showwish.go): each says and stops only what they want themselves. How its
// episodes are got, its profile and what is said of a single episode are for all
// of them. What is written here takes effect at once for work that is under way
// (wanted); the episodes follow in the next pass (ReconcileShow), but for one that
// is switched off by itself.

// ShowEdit is what an edit changes of a kept show; nil leaves a part as it is.
type ShowEdit struct {
	// Policy is the editor's own wish, who keeps the show from then on. Without
	// Since: as in their last one, or from now if Future is new to them.
	Policy  *Policy
	Feeds   *bool
	Auto    *bool
	Profile *string // for the episodes the show alone keeps
}

// KeepShow keeps a show for p, with what want asks for beside what p wants of it
// already: a press adds and never takes away. A nil want is the default
// (DefaultShowPolicy). The first press settles the profile. A show nobody
// keeps any more starts anew, whether its episodes have gone already or not.
func (s Service) KeepShow(ctx context.Context, p Principal, key core.RatingKey, want *Policy) (Keep, error) {
	if !p.allows("sources.manage") {
		return Keep{}, ErrForbidden
	}
	k := Keep{TitleKey: key, Scope: ScopeShow, Slot: AutoSlot}
	// Whether it is needed is known only in the transaction, and so is
	// whether it matters that there is none.
	var lacking error
	k.Profile, lacking = s.profile(ctx, p, key)
	policy := ShowPolicy{Policy: Policy{All: true, Future: true}, Feeds: true, Auto: true}
	if want != nil {
		policy.Policy = *want
	}
	return s.Store.keepShow(ctx, s.inVersions(ctx, k), policy, p.reason(), lacking)
}

// EditShow changes a kept show. id and revision are the keep's as it was shown:
// another edit since then is ErrStale. The id is never given again, so an edit
// cannot meet a show that was ended and kept anew.
func (s Service) EditShow(ctx context.Context, p Principal, id, revision int64, e ShowEdit) (Keep, error) {
	if !p.allows("sources.manage") {
		return Keep{}, ErrForbidden
	}
	return s.Store.editShow(ctx, p.reason(), id, revision, e)
}

// ChooseEpisode says for an episode of a kept show, by itself, that it is kept
// or that it is not, whatever the policy says of its season. Off lets go of its
// copy, also if it was off before and has got one or is known only now. id is who the
// episode at that key was when it was shown ("tvdb:22"): that one is meant,
// also if the numbers changed since, and one that the catalogue does not have
// any more as long as it is kept. Without an id it is the one at the key. Whatever
// a preview lists can be switched, whether a pass has seen it or not. byItself
// reports whether somebody else keeps an episode that is off now: then it stays kept.
func (s Service) ChooseEpisode(ctx context.Context, p Principal, show, episode core.RatingKey, id string, on bool) (byItself bool, err error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	// All that asks the catalogue comes before the transaction holds a lock.
	var list *core.EpisodeList
	if s.Episodes != nil {
		if list, err = s.storedEpisodes(ctx, show); err != nil {
			return false, err
		}
	}
	return s.Store.chooseEpisode(ctx, p, show, episode, id, on, list)
}

// UnkeepShow stops keeping a show for p and reports whether another person
// still keeps it. ErrNotFound when p had no part in it.
func (s Service) UnkeepShow(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	return s.unkeep(ctx, p, key, ScopeShow)
}

// showReady is nil once shows can be kept.
func (s *Store) showReady(ctx context.Context) error {
	ok, err := s.applied(ctx, "keep", renumberStep, everHeldStep, showReasonsStep, showPassStep)
	if err == nil && !ok {
		err = ErrPending
	}
	return err
}

// keepShow adds r to the show's reasons, making its keep if there is none. A
// show nobody keeps any more, whose episodes are still to go, is kept anew
// with what is asked for now, its episodes' own choices forgotten. What a person
// asks for comes beside what they want of it, or what it wants for lists alone. A
// list's wish is as the list says, and counts only while no person keeps the show
// (together). One that rests is as new for whoever wants it next, but for the
// choices, and nothing that is held ends by that. lacking is why k has no profile,
// if it has none: the error of a show that needs one.
func (s *Store) keepShow(ctx context.Context, k Keep, want ShowPolicy, r Reason, lacking error) (Keep, error) {
	return s.keepShowAs(ctx, k, want, r, lacking, false)
}

// keepShowAs is keepShow, or with fresh for a show that nobody keeps: one that
// somebody kept meanwhile is ErrStale.
func (s *Store) keepShowAs(ctx context.Context, k Keep, want ShowPolicy, r Reason, lacking error, fresh bool) (out Keep, err error) {
	if k.TitleKey.Kind() != core.KindShow || !validReason(r.Reason) || r.Reason == ReasonMonitor {
		return Keep{}, errors.New("keep: expected a show and a reason of its own")
	}
	woken, press := false, want
	err = s.personTx(ctx, func(tx *sql.Tx) error {
		want := press
		woken = false
		st := s.WithTx(tx)
		if err := st.showReady(ctx); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		asked := want.Policy
		want.Policy = asked.since(Policy{}, at)
		monitor, err := json.Marshal(want)
		if err != nil {
			return err
		}
		now := ms(s.now())
		if out, err = scanKeep(tx.QueryRowContext(ctx, `INSERT INTO keep_titles(title_key,scope,slot,profile,monitor,created_at,updated_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(title_key,scope,slot) DO UPDATE SET slot=excluded.slot RETURNING `+keepColumns, k.TitleKey, ScopeShow, cmp.Or(k.Slot, AutoSlot), k.Profile, string(monitor), now, now)); err != nil {
			return err
		}
		sh, err := st.readShow(ctx, out.ID)
		if err != nil {
			return err
		}
		if fresh && sh.kept {
			return ErrStale
		}
		wishes, err := st.wishes(ctx, out.ID)
		if err != nil {
			return err
		}
		moved, err := s.insertReason(ctx, tx, out, r, now, "")
		if err != nil {
			return err
		}
		want.Policy = sh.pressed(wishes, r, asked, at)
		wished, err := st.wish(ctx, out.ID, r, want.Policy)
		if err != nil {
			return err
		}
		next, profile := want, k.Profile
		if sh.kept && !sh.left {
			wishes[r] = want.Policy
			next, profile = sh.policy, sh.profile
			next.Policy = together(wishes)
		} else {
			if lacking != nil {
				return lacking
			}
			if !sh.kept {
				if _, err := tx.ExecContext(ctx, `DELETE FROM keep_show_choices WHERE show_id=?`, sh.id); err != nil {
					return err
				}
				if err := st.beginVersions(ctx, sh, k); err != nil {
					return err
				}
			}
			if err := s.evidence(ctx, tx, EvidenceKeep(out.ID)); err != nil {
				return err
			}
		}
		if woken, err = st.changeShow(ctx, sh, next, profile, r, wished && r.person()); err != nil {
			return err
		}
		if !woken {
			if woken = moved; moved {
				return s.notify(ctx, tx)
			}
			return nil
		}
		out, err = st.Get(ctx, out.ID)
		return err
	})
	if woken && err == nil {
		s.wake(ctx)
	}
	return out, err
}

// lockShow locks the kept show where selects and reads it. One nobody keeps is
// ErrNotFound.
func (s *Store) lockShow(ctx context.Context, where string, args ...any) (showRow, error) {
	if err := s.showReady(ctx); err != nil {
		return showRow{}, err
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND `+where+store.ForUpdate(store.DialectOf(s.pool)), args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return showRow{}, ErrNotFound
	}
	if err != nil {
		return showRow{}, err
	}
	sh, err := s.readShow(ctx, id)
	if err == nil && !sh.kept {
		err = ErrNotFound
	}
	return sh, err
}

func (s *Store) editShow(ctx context.Context, r Reason, id, revision int64, e ShowEdit) (out Keep, err error) {
	woken := false
	err = s.personTx(ctx, func(tx *sql.Tx) error {
		woken = false
		st := s.WithTx(tx)
		sh, err := st.lockShow(ctx, `id=?`, id)
		if err != nil {
			return err
		}
		if sh.revision != revision {
			return ErrStale
		}
		next, profile, wished := sh.policy, sh.profile, false
		if e.Policy != nil {
			wishes, err := st.wishes(ctx, sh.id)
			if err != nil {
				return err
			}
			at, err := st.DatabaseTime(ctx)
			if err != nil {
				return err
			}
			mine, there := wishes[r]
			want := e.Policy.since(mine, at)
			if !there {
				if _, err := s.insertReason(ctx, tx, Keep{ID: sh.id, TitleKey: sh.key, Scope: ScopeShow}, r, ms(s.now()), ""); err != nil {
					return err
				}
			}
			if wished, err = st.wish(ctx, sh.id, r, want); err != nil {
				return err
			}
			wishes[r] = want
			next.Policy = together(wishes)
		}
		if e.Feeds != nil {
			next.Feeds = *e.Feeds
		}
		if e.Auto != nil {
			next.Auto = *e.Auto
		}
		if e.Profile != nil {
			if profile = *e.Profile; profile == "" {
				return errors.New("keep: a show needs a profile")
			}
		}
		if woken, err = st.changeShow(ctx, sh, next, profile, r, wished); err != nil {
			return err
		}
		out, err = st.Get(ctx, sh.id)
		return err
	})
	if woken && err == nil {
		s.wake(ctx)
	}
	return out, err
}

// takesAway reports whether next takes something away from what the show wants. One
// that rests wants nothing, and keeps what it holds.
func (sh showRow) takesAway(next Policy) bool { return !sh.left && sh.policy.narrows(next) }

// narrowedBy is what the show wanted before, with what a person takes away from it
// by next: all that wanted since the last pass that saw to such an edit.
func (sh showRow) narrowedBy(next Policy) *Policy {
	switch {
	case sh.left:
		return nil // nothing it holds is taken away
	case !sh.takesAway(next):
		return sh.narrowed
	case sh.narrowed == nil:
		return &sh.policy.Policy
	}
	before := sh.narrowed.widened(sh.policy.Policy)
	return &before
}

// wishesChanged has a show that was read as sh follow what those who still keep it
// want, after a reason of it was taken off.
func (s *Store) wishesChanged(ctx context.Context, sh showRow, by Reason) (bool, error) {
	wishes, err := s.wishes(ctx, sh.id)
	if err != nil {
		return false, err
	}
	next := sh.policy
	next.Policy = together(wishes)
	return s.changeShow(ctx, sh, next, sh.profile, by, by.person())
}

// changeShow is the one way what a show wants is changed, for a press, an edit
// and a stop, with the show locked and read as sh. If a person takes away something
// of what it wanted, the policy it had is kept until a pass has seen to it, with those
// of all such edits before the pass (narrowedBy): only so can the pass tell what a
// person took away from what a corrected date did, or a reason that went and is no
// person's. wished says that some wish is another one now: then the revision is raised
// also when the show wants the same, so that nobody edits what they have not seen.
// That stops a pass that is under way. It reports false if there is nothing to
// change. A show nobody kept changes in any case: it is a new one that has the old
// one's place (anew). So does one that rests: nothing it held is taken away, and what
// its seasons went by before does not count (startOver).
func (s *Store) changeShow(ctx context.Context, sh showRow, next ShowPolicy, profile string, by Reason, wished bool) (bool, error) {
	was, err := json.Marshal(sh.policy)
	if err != nil {
		return false, err
	}
	now, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	same := string(was) == string(now) && sh.profile == profile
	if same && sh.kept && !sh.left {
		if !wished {
			return false, nil
		}
		return true, s.showChanged(ctx, sh.id)
	}
	before, result, write := "", "changed", false
	if !sh.kept && sh.looks > 0 { // it was kept before
		before, write = anew, true
	} else if sh.left {
		if write = true; sh.anew { // the end before is still to be seen to
			before = anew
		}
	} else if (by.person() || s.by != 0) && sh.policy.narrows(next.Policy) {
		result = "narrowed"
		if !sh.anew {
			raw, err := json.Marshal(ShowPolicy{Policy: *sh.narrowedBy(next.Policy)})
			if err != nil {
				return false, err
			}
			before, write = string(raw), true
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_titles SET monitor=?,profile=?,narrowed=CASE WHEN ?=1 THEN ? ELSE narrowed END,updated_at=? WHERE id=?`,
		string(now), profile, store.BoolInt(write), before, ms(s.now()), sh.id); err != nil {
		return false, err
	}
	if err := s.askShowLosses(ctx, sh.id); err != nil {
		return false, err
	}
	if sh.kept {
		if err := s.recordNow(ctx, HistoryEvent{Title: sh.key, Event: EventShowChanged, Result: result, Actor: by.actor()}); err != nil {
			return false, err
		}
	}
	whole := sh.left || sh.profile != profile || sh.kept && next.Auto && !sh.policy.Auto
	if whole || sh.kept && next.narrows(sh.policy.Policy) {
		at, err := s.DatabaseTime(ctx)
		if err != nil {
			return false, err
		}
		var of func(int) bool // only the seasons of which more is wanted, if that is all
		if !whole {
			of = func(season int) bool { return next.adds(sh.policy.Policy, season) }
		}
		if err := s.startOver(ctx, sh.key, at, sh.kept, of); err != nil {
			return false, err
		}
	}
	return true, s.showChanged(ctx, sh.id)
}

// askShowLosses has the losses looked at that a show's settings can keep from being made
// up for.
func (s *Store) askShowLosses(ctx context.Context, show int64) error {
	return s.changeLosses(ctx, lossChange{where: `why IN (?,?,?,?) AND keep_id IN (` + showRowsSQL + `)`, args: []any{lossAutoOff, lossNotWanted, lossUnfit, lossAnother, showReason(show).Source}})
}

// showChanged raises a show's revision and has it and its seasons looked at.
func (s *Store) showChanged(ctx context.Context, id int64) error {
	s.touchShow(id)
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	if err := changed(s.db.ExecContext(ctx, `UPDATE keep_titles SET revision=revision+1,looks=looks+1,look_at=? WHERE id=?`, ms(at), id)); err != nil {
		return err
	}
	if turns, err := s.applied(ctx, "keep", seasonTurnStep); err != nil {
		return err
	} else if turns {
		if _, err := s.askWhere(ctx, at, `show_key=(SELECT title_key FROM keep_titles WHERE id=?)`, id); err != nil {
			return err
		}
	}
	tx, ok := s.db.(*sql.Tx)
	if !ok {
		return errors.New("keep: a show is changed in a transaction")
	}
	return s.notify(ctx, tx)
}

// chooseEpisode is ChooseEpisode. In a show that people keep the choice is one of the
// show's. In one that only lists keep an episode that is switched on is that
// person's own: it is theirs as after a press on it, whatever the lists do. Switched
// off it is not theirs any more either, whoever keeps the show by then.
func (s *Store) chooseEpisode(ctx context.Context, p Principal, show, episode core.RatingKey, id string, on bool, list *core.EpisodeList) (byItself bool, err error) {
	about := parseStory(id, "")
	if id != "" && !about.Known() {
		return false, ErrNotFound
	}
	woken := false
	err = s.personTx(ctx, func(tx *sql.Tx) error {
		woken, byItself = false, false
		st := s.WithTx(tx)
		sh, err := st.lockShow(ctx, `title_key=? AND slot=?`, show, AutoSlot)
		if err != nil {
			return err
		}
		r, now, keeps, err := st.episode(ctx, sh, list, episode, about)
		if err != nil {
			return err
		}
		var ofPeople bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=? AND reason IN (`+peopleReasons+`))`, sh.id).Scan(&ofPeople); err != nil {
			return err
		}
		choice, event := choiceOff, EventSwitchedOff
		if on {
			choice, event = choiceOn, EventSwitchedOn
		}
		ids := make([]int64, len(keeps))
		for i, k := range keeps {
			ids[i] = k.id
		}
		// What follows changes one keep after another: a wish of its own begins a search for
		// each, and switched off a keep may end with all there is of it.
		if !on || !ofPeople && len(ids) > 1 {
			if _, err := st.lockTitles(ctx, ids, titleLocks{oneByOne: len(ids) > 1}); err != nil {
				return err
			}
		}
		var again int64 // said by its other id before: the last word is the only one
		if now != r.id {
			if again, err = changedRows(tx.ExecContext(ctx, `DELETE FROM keep_show_choices WHERE show_id=? AND episode=?`, sh.id, now)); err != nil {
				return err
			}
		}
		var said, spoken, ends bool // spoken: it is another word than before
		if on && !ofPeople {
			var did bool
			if did, spoken, err = st.ownWish(ctx, tx, sh, r, keeps, p.reason()); err == nil && did && !spoken {
				woken = true
				return s.notify(ctx, tx)
			}
		} else {
			before := map[string]saying{}
			if err := st.readChoices(ctx, before, sh.id, ` AND episode=?`, r.who()); err != nil {
				return err
			}
			said, spoken = true, again > 0 || before[r.who()].choice != choice
			err = st.say(ctx, sh.id, r.who(), choice)
		}
		if err != nil {
			return err
		}
		var ofShow []int64
		for _, k := range keeps {
			if on {
				break
			}
			_, own, err := st.removeReason(ctx, k.id, p.reason())
			if err != nil {
				return err
			}
			if ends = ends || own || k.byShow; k.byShow {
				ofShow = append(ofShow, k.id)
			}
		}
		if len(keeps) > 0 && !on {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_reasons WHERE reason<>'monitor' AND keep_id IN (`+marks(len(ids))+`))`, anys(ids)...).Scan(&byItself); err != nil {
				return err
			}
		}
		if !said && !spoken && !ends {
			return nil
		}
		if spoken {
			if err := st.recordNow(ctx, HistoryEvent{Title: r.key, Event: event, Actor: p.ID}); err != nil {
				return err
			}
		}
		// Here and not in a pass: only now is it certain which one is meant.
		if len(ofShow) > 0 {
			if err := st.letGo(ctx, sh, ofShow, false); err != nil {
				return err
			}
		}
		woken = true
		if on && spoken {
			now, err := st.DatabaseTime(ctx)
			if err != nil {
				return err
			}
			if err := st.startOver(ctx, sh.key, now, false, func(season int) bool { return season == r.season }); err != nil {
				return err
			}
		}
		return st.showChanged(ctx, sh.id)
	})
	if woken && err == nil {
		s.wake(ctx)
	}
	return byItself, err
}

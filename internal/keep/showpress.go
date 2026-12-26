package keep

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ErrNoProfile is a press for a profile there is none of.
var ErrNoProfile = errors.New("keep: no such profile")

// ErrNotLoaded is a press that takes something away from a show whose episodes
// the catalogue does not have now: nobody can say what would go.
var ErrNotLoaded = errors.New("keep: the show's episodes are not stored")

// ShowPress is what a person asks of a show at once (PressShow).
type ShowPress struct {
	// KeepID and Revision are the show's as it was shown; zero if nobody kept it.
	KeepID, Revision int64
	// Wish is what they want of the show from then on. Nil: what they want
	// already. Who had no part in it wants the whole show then, unless the press is
	// for its Profile, which gives them none.
	Wish    *Policy
	Profile *string
	Set     string // the LetGo that they agreed to
}

// LetGo is what a change of a show lets go of: episodes with a copy that nobody
// else keeps. Set names exactly these. As an error it is that of a press which was
// not agreed to; then nothing was written.
type LetGo struct {
	Episodes int
	Set      string         // empty for none
	keeps    map[int64]bool // of these
}

func (l *LetGo) Error() string { return fmt.Sprintf("keep: %d episodes would be let go", l.Episodes) }

// KeptShow is a show as a person sees it.
type KeptShow struct {
	Entry
	Wish    *Policy // their own; nil if they have no part in it
	Policy  Policy  // what anybody wants
	By      []ShowWish
	Preview Preview // of that policy, without the episodes
}

// ShowWish is what one person wants of a show.
type ShowWish struct {
	Person int64
	Wish   Policy
}

// PressShow keeps a show for p as in says, whether they or somebody else keep it
// already or not, in one transaction. Without in it is a plain press, which only
// adds (KeepShow). What is not of the show as it is now is ErrStale, and what would
// let go of episodes without their agreement is a LetGo. Of the KeptShow it returns
// the keep, the wish and the policy.
func (s Service) PressShow(ctx context.Context, p Principal, key core.RatingKey, in *ShowPress) (out KeptShow, err error) {
	if !p.allows("sources.manage") {
		return out, ErrForbidden
	}
	if s.Episodes == nil {
		return out, ErrClosing
	}
	if in != nil && in.Profile != nil && (*in.Profile == "" || s.KnownProfile != nil && !s.KnownProfile(*in.Profile)) {
		return out, ErrNoProfile
	}
	// All that asks the catalogue comes before the transaction holds a lock.
	list, err := s.storedEpisodes(ctx, key)
	if err != nil {
		return out, err
	}
	if list == nil && (in == nil || in.KeepID == 0) {
		return out, ErrNotCatalogued
	}
	show := Keep{TitleKey: key, Scope: ScopeShow, Slot: AutoSlot}
	var lacking error
	if show.Profile, lacking = s.profile(ctx, p, key); in != nil && in.KeepID == 0 && in.Profile != nil {
		show.Profile, lacking = *in.Profile, nil
	}
	show = s.inVersions(ctx, show)
	err = s.Store.personTx(ctx, func(tx *sql.Tx) error {
		out = KeptShow{}
		st := s.Store.WithTx(tx)
		k, err := st.pressShow(ctx, p.reason(), show, lacking, in, list)
		if err != nil {
			return err
		}
		sh, err := st.readShow(ctx, k.ID)
		if err != nil {
			return err
		}
		out.Entry = Entry{Keep: k}
		return st.readWishes(ctx, &out, sh, p)
	})
	if err != nil {
		return KeptShow{}, err
	}
	s.Store.wake(ctx)
	return out, nil
}

// storedEpisodes is what the catalogue has stored of a show, nil for one it does
// not have.
func (s Service) storedEpisodes(ctx context.Context, key core.RatingKey) (*core.EpisodeList, error) {
	l, err := s.Episodes(ctx, key)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	return &l, err
}

func (s *Store) pressShow(ctx context.Context, r Reason, k Keep, lacking error, in *ShowPress, list *core.EpisodeList) (Keep, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return Keep{}, err
	}
	whole := DefaultShowPolicy(at)
	if in == nil {
		return s.keepShow(ctx, k, whole, r, lacking)
	}
	sh, err := s.lockShow(ctx, `title_key=? AND slot=?`, k.TitleKey, k.Slot)
	switch {
	case errors.Is(err, ErrNotFound) && in.KeepID == 0:
		if in.Wish != nil {
			whole.Policy = *in.Wish
		}
		// Nothing was locked: somebody can keep it before this does.
		return s.keepShowAs(ctx, k, whole, r, lacking, true)
	case errors.Is(err, ErrNotFound):
		return Keep{}, ErrStale // it is over since
	case err != nil:
		return Keep{}, err
	case sh.id != in.KeepID || sh.revision != in.Revision:
		return Keep{}, ErrStale
	}
	wishes, err := s.wishes(ctx, sh.id)
	if err != nil {
		return Keep{}, err
	}
	e := ShowEdit{Policy: in.Wish, Profile: in.Profile}
	if mine, there := wishes[r]; e.Policy != nil {
		want := e.Policy.since(mine, at)
		e.Policy, wishes[r] = &want, want
	} else if !there && in.Profile == nil {
		want := sh.pressed(wishes, r, whole.Policy, at)
		e.Policy, wishes[r] = &want, want
	}
	goes, err := s.lettingGo(ctx, sh, wishes, list)
	switch {
	case err != nil:
		return Keep{}, err
	case goes == nil:
		// What an earlier change lets go was agreed to then: only one that takes
		// something away itself needs the episodes.
		if sh.takesAway(together(wishes)) {
			return Keep{}, ErrNotLoaded
		}
	case goes.Set != "" && goes.Set != in.Set:
		return Keep{}, goes
	}
	return s.editShow(ctx, r, sh.id, sh.revision, e)
}

// lettingGo is what the next pass over a show, which is as sh, lets go of with
// these wishes for it: also what an earlier change left to it. It goes by the
// pass's own rule. Nil: something is taken away, now or by an earlier change, and
// today's episodes are not known.
func (s *Store) lettingGo(ctx context.Context, sh showRow, wishes map[Reason]Policy, list *core.EpisodeList) (*LetGo, error) {
	stored, choices := map[core.RatingKey]memberRow{}, map[string]saying{}
	if err := errors.Join(s.readMembers(ctx, stored, sh.id, ``), s.readChoices(ctx, choices, sh.id, ``)); err != nil {
		return nil, err
	}
	keeps, err := s.readShowKeeps(ctx, sh.id)
	if err != nil {
		return nil, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	next := together(wishes)
	sh.narrowed = sh.narrowedBy(next)
	sh.policy.Policy, sh.kept, sh.left = next, len(wishes) > 0, rests(wishes)
	if sh.left {
		sh.narrowed = nil
	}
	if list = sh.today(list); list == nil && sh.kept && (sh.anew || sh.narrowed != nil) {
		return nil, nil
	}
	ends := planShow(sh, list, stored, choices, keeps, now).end
	out, sum := &LetGo{keeps: map[int64]bool{}}, sha256.New()
	for _, k := range keeps { // in the order of their IDs
		if k.held && !k.listed && slices.Contains(ends, k.id) {
			out.keeps[k.id] = true
			fmt.Fprintln(sum, k.id, k.key, k.about.id())
		}
	}
	if out.Episodes = len(out.keeps); out.Episodes > 0 {
		out.Set = hex.EncodeToString(sum.Sum(nil)[:8])
	}
	return out, nil
}

// today is the list as the show's pass goes by it: none if a link was followed to
// another show, or if nothing was ever loaded of this one in the order it is in. Another
// order than the show had is not loaded before it has an episode of its own.
func (sh showRow) today(list *core.EpisodeList) *core.EpisodeList {
	if list == nil || list.Show != sh.key || len(list.Seasons)+len(list.Episodes) == 0 {
		return nil
	}
	if sh.by != "" && sh.by != list.Order.Normalized().Source && !slices.ContainsFunc(list.Episodes, func(e core.ListedEpisode) bool { return !e.Beside }) {
		return nil
	}
	return list
}

func (s *Store) readWishes(ctx context.Context, out *KeptShow, sh showRow, p Principal) error {
	wishes, err := s.wishes(ctx, sh.id)
	out.Policy = sh.policy.Policy
	by := map[int64]Policy{} // somebody can have asked for it and keep it
	for r, wish := range wishes {
		if r.person() {
			by[r.id()] = by[r.id()].widened(wish)
		}
		if r == p.reason() {
			out.Wish = &wish
		}
	}
	for _, id := range slices.Sorted(maps.Keys(by)) {
		out.By = append(out.By, ShowWish{id, by[id]})
	}
	return err
}

// Show reads a kept show: what is wanted of it, and how far it has come.
func (s Service) Show(ctx context.Context, p Principal, key core.RatingKey, e Evidence) (out KeptShow, err error) {
	if !p.allows("sources.view") {
		return out, ErrForbidden
	}
	if s.Episodes == nil {
		return out, ErrClosing
	}
	list, err := s.storedEpisodes(ctx, key)
	if err != nil {
		return out, err
	}
	err = s.Store.snapshot(ctx, func(st *Store) error {
		k, err := st.Find(ctx, key, ScopeShow, AutoSlot)
		if err != nil {
			return err
		}
		var page Page
		if err := st.readKeeps(ctx, &page, []int64{k.ID}, e); err != nil {
			return err
		}
		if len(page.Keeps) != 1 {
			return ErrNotFound // nobody keeps it any more
		}
		out.Entry = page.Keeps[0]
		sh, err := st.readShow(ctx, k.ID)
		if err != nil {
			return err
		}
		if err := st.readWishes(ctx, &out, sh, p); err != nil {
			return err
		}
		if list = sh.today(list); list == nil {
			list = &core.EpisodeList{Show: key, Order: core.EpisodeOrder{Source: sh.by}}
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		out.Preview, err = st.previewShow(ctx, *list, sh.policy.Policy, sh, now)
		out.Preview.Episodes = nil
		for i, season := range out.Preview.Seasons {
			if p, ok := out.Entry.seasons[season.Season]; ok {
				out.Preview.Seasons[i].Progress = &p
			}
		}
		return err
	})
	if err != nil {
		return KeptShow{}, err
	}
	return out, nil
}

// besidesSQL are the episodes of a show that are kept and not for the show itself.
var besidesSQL = keepsSQL + `k.scope='title' AND k.slot=? AND k.title_key IN (SELECT key FROM catalog_titles WHERE show_key=? AND type='episode')
 AND NOT EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=k.id AND r.reason='monitor' AND r.source=?)`

// previewShow is previewOf for a show as it is, kept or not: with what people said of
// single episodes, and with the copies the show holds of some that the list does not
// have. What is kept is told by the episode it is about, as in a pass, and not by the
// number it still has.
func (s *Store) previewShow(ctx context.Context, list core.EpisodeList, p Policy, sh showRow, now time.Time) (Preview, error) {
	stored, choices, keeps := map[core.RatingKey]memberRow{}, map[string]saying{}, []showKeep(nil)
	if !sh.kept {
		sh = showRow{}
	} else if err := errors.Join(s.readMembers(ctx, stored, sh.id, ``), s.readChoices(ctx, choices, sh.id, ``)); err != nil {
		return Preview{}, err
	} else if keeps, err = s.readShowKeeps(ctx, sh.id); err != nil {
		return Preview{}, err
	}
	own := len(keeps)
	besides, err := s.showKeeps(ctx, besidesSQL, AutoSlot, int64(list.Show), showReason(sh.id).Source)
	if err != nil {
		return Preview{}, err
	}
	at, listed, kept := sh.with(list, stored, choices), map[core.RatingKey]bool{}, map[core.RatingKey]int64{}
	for _, e := range list.Episodes {
		listed[e.Key] = true
	}
	var unlisted []PreviewEpisode
	for i, k := range append(keeps, besides...) {
		k = at.told(k)
		r, there := at.place(k)
		if there && listed[r.key] {
			if kept[r.key] == 0 {
				kept[r.key] = k.id
			}
			continue
		}
		if i >= own || !k.held {
			continue
		}
		e := PreviewEpisode{ListedEpisode: core.ListedEpisode{Key: k.key}, ID: k.about.id(), State: PreviewLeftOut, By: ByAbsence, Aired: true, keep: k.id}
		if !there {
			r, there = stored[k.key]
		}
		if there {
			e.Season, e.Episode = r.season, r.episode
		} else if !k.key.Allocated() {
			e.Season, e.Episode = k.key.Season(), k.key.Episode()
		}
		unlisted = append(unlisted, e)
	}
	out := previewOf(list, p, now, kept, func(key core.RatingKey) *bool { return at.choice(at.rows[key]) })
	out.Kept += len(unlisted)
	// Behind those of its season that are listed.
	out.Episodes = append(out.Episodes, unlisted...)
	slices.SortStableFunc(out.Episodes, func(a, b PreviewEpisode) int { return cmp.Compare(a.Season, b.Season) })
	return out, nil
}

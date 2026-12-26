package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The turn of a season in a list of titles: one search for all of its episodes, as a
// person can press it, that asks everybody once. It goes on in the loop of the seasons,
// since nobody who presses waits for that, and the next title follows when it has ended.
//
// What it finds for episodes that miss their copy is taken by the season's own turn, as
// what Keep finds by itself is. So it is made only for a show that has that done (Auto), of
// whose sources one has something that is taken. Else its answers would be for nobody, and its episodes
// go into the list one by one, as those do that cannot be searched by their season.
//
// It is the search for a better copy too, of each episode that a Search would look for one
// for. What is better by its name becomes the written answer of an upgrade, as with the
// feeds (copyfed.go), which asks nobody again.

// listedSeason is what became of the turn of a season.
type listedSeason struct {
	walkEnd
	silent *core.SourceAnswers // of a search that no source answered (silentTurn)
	until  time.Time           // else a person's search of the season comes first, until then
	said   error               // why some of its episodes got nothing, to be told of
}

// Season does the turn of a season if one has it. It is called by the loop of the
// seasons, beside Next. did says that the list goes on.
func (w *Walks) Season(ctx context.Context) (did bool, err error) {
	t := w.season.Load()
	if t == nil {
		return false, nil
	}
	s := w.Service.Store
	var there bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_walk_titles WHERE id=? AND begun_at>0)`, t.id).Scan(&there); err != nil {
		return false, err
	}
	if there {
		end, err := w.searchSeason(ctx, seasonKey{t.Key, t.Season})
		if err == nil {
			err = w.endSeason(ctx, *t, end)
		}
		if err != nil {
			written, err := s.failedTurn(ctx, &w.seasonFailed, *t, err)
			if written {
				w.season.Store(nil)
			}
			return written, err
		}
		w.season.Store(nil)
		return true, end.said
	}
	w.season.Store(nil)
	return true, nil
}

func (w *Walks) endSeason(ctx context.Context, t walkTitle, end listedSeason) error {
	s := w.Service.Store
	now, err := s.DatabaseTime(ctx)
	switch {
	case err != nil:
		return err
	case end.silent != nil:
		return w.silentTurn(ctx, t, end.silent, false, now)
	case !end.until.IsZero():
		return s.backTurn(ctx, t, now, end.until)
	case end.passed == "":
		w.vain.Store(0)
	}
	return s.endTurn(ctx, t, end.walkEnd)
}

// searchSeason is the search of a season for a list.
func (w *Walks) searchSeason(ctx context.Context, season seasonKey) (end listedSeason, err error) {
	s := w.Service
	if s.ReviewSeason == nil || s.Season == nil || s.CatalogTitle == nil {
		return end, ErrSearchFailed
	}
	if ok, err := s.Store.applied(ctx, "keep", 22, seasonStep, seasonAutoStep, seasonTurnStep); err != nil || !ok {
		return end, errors.Join(err, ErrPending)
	}
	ctx, done, ok := s.enter(ctx)
	if !ok {
		return end, ErrClosing
	}
	defer done()
	ctx, stop := context.WithTimeout(ctx, seasonAutoDeadline)
	defer stop()
	numbers, err := s.numbers(ctx, season.show)
	if err != nil {
		return end, err
	}
	var members, missing, held, left []seasonEpisode
	var takes bool
	if err := s.Store.snapshot(ctx, func(st *Store) (err error) {
		if members, err = st.seasonKeeps(ctx, season, nil, numbers); err != nil {
			return err
		}
		if missing, err = st.withoutCopy(ctx, slices.Clone(members)); err != nil {
			return err
		}
		if takes, err = st.showTakes(ctx, season.show); err != nil || !takes || !inVersions(members) {
			return err
		}
		// The sources of one version are not asked for what nothing is searched for by itself.
		missing, left, err = st.vacant(ctx, missing)
		return err
	}); err != nil {
		return end, err
	}
	served := func(e seasonEpisode) bool {
		has, known := s.Store.seasonServed(e.keep.Asker())
		return has && known
	}
	misses := map[int64]bool{}
	for _, e := range missing {
		misses[e.keep.ID] = true
	}
	for _, e := range members {
		if !misses[e.keep.ID] && !slices.ContainsFunc(left, func(l seasonEpisode) bool { return l.keep.ID == e.keep.ID }) {
			held = append(held, e)
		}
	}
	missing, _ = s.rankedEpisodes(ctx, season, nil, missing)
	held, _ = s.rankedEpisodes(ctx, season, nil, held)
	var pressed *core.Title
	var better map[int64]searchAsk // by the rows of the episodes
	if at := slices.IndexFunc(missing, served); at >= 0 && takes {
		pressed = missing[at].title
	}
	if pressed != nil || len(missing) == 0 && len(held)+len(left) > 0 {
		var none Passed
		if better, none, err = w.wantBetter(ctx, held); err != nil {
			return end, err
		}
		if pressed == nil && len(better) == 0 {
			if end.passed = none; len(left) > 0 {
				end.passed = PassedBusy
			}
			return end, nil
		}
		if pressed == nil {
			pressed = held[slices.IndexFunc(held, func(e seasonEpisode) bool { _, ok := better[e.keep.ID]; return ok })].title
		}
	}
	if pressed == nil {
		if end.each, err = s.outNow(ctx, members); err == nil && len(end.each) == 0 {
			end.passed = PassedUnwanted
		}
		end.instead = len(end.each) > 0
		return end, err
	}
	id := listBatch + rand.Text()
	start := &listStart{}
	kept, reserved, err := s.Store.startSeason(ctx, season, id, pressed, numbers, nil, start)
	if errors.Is(err, ErrNotFound) {
		end.passed = PassedUnwanted
		return end, nil
	} else if err != nil {
		return end, err
	}
	if !reserved {
		if end.until = start.notBefore; start.answered {
			end.passed, end.until = PassedRecent, time.Time{}
		}
		return end, nil
	}
	// Those that miss a copy come first, for the time can be over before all are ranked.
	first := func(e seasonEpisode) bool { return misses[e.keep.ID] }
	kept = slices.Concat(slices.DeleteFunc(slices.Clone(kept), func(e seasonEpisode) bool { return !first(e) }), slices.DeleteFunc(kept, first))
	search := seasonEnd{list: true, several: inVersions(kept)}
	search.episodes, search.late = s.rankedEpisodes(ctx, season, nil, kept)
	if search.several {
		// It asks for the rows that miss a copy (vacant) or want a better one. The others are ranked
		// with that where it asked all of their sources, and are left as they are else.
		asked := askersOf(slices.DeleteFunc(slices.Clone(search.episodes), func(e seasonEpisode) bool {
			_, wants := better[e.keep.ID]
			return !first(e) && !wants
		}))
		search.episodes = slices.DeleteFunc(search.episodes, func(e seasonEpisode) bool {
			as := e.keep.Asker()
			if slices.Contains(asked, as) || s.Covers != nil && s.Covers(asked, as) {
				return false
			}
			search.others = append(search.others, e.keep.ID)
			return true
		})
	}
	// The season's own turn takes torrents, and NZBs unless a server is there that does not know
	// them. An episode for which there are only such goes on by itself then, as do those that
	// the search had no time for.
	nzbs := s.Later != nil && w.Later != nil && w.Later() != nil
	if nzbs {
		if nzbs, err = s.Store.applied(ctx, "keep", SeasonNZBStep); err == nil && nzbs && w.NZBsKnown != nil {
			nzbs, err = w.NZBsKnown(ctx)
		}
		if err != nil {
			return end, err
		}
	}
	taken := func(r core.Release) bool {
		if r.Protocol != core.ProtocolUsenet || !nzbs {
			return r.TorrentInfoHash() != ""
		}
		_, ok := s.Later(r)
		return ok
	}
	// Of what is better than a copy only the picks are kept: whole releases of a long season are
	// too large for that.
	wants := map[int64]betterThan{}
	for _, e := range search.episodes {
		if _, ok := better[e.keep.ID]; !ok {
			continue
		}
		if than, held, err := w.betterThan(ctx, e); err != nil {
			return end, err
		} else if held {
			wants[e.keep.ID] = than
		}
	}
	var later func(core.Release) (core.Release, bool)
	if w.Later != nil {
		later = w.Later()
	}
	offered, picks := make([]bool, len(search.episodes)), map[int64][]Pick{}
	search.each = func(i int, r core.KeepSeasonReview) {
		e := search.episodes[i]
		offered[i] = first(e) && slices.ContainsFunc(r.Eligible, taken)
		if than, ok := wants[e.keep.ID]; ok {
			picks[e.keep.ID] = FoundPicks(slices.DeleteFunc(slices.Clone(r.Eligible), func(r core.Release) bool {
				is, err := than(r)
				return err == nil && !is // upgradeEach tells of an error
			}), later)
		}
	}
	result, failed, err := s.runSeason(core.WithListSearch(ctx), season, id, search)
	switch {
	case err != nil:
		return end, err
	case ctx.Err() != nil:
		return end, ctx.Err()
	case result.answers.Noted() && !result.answered():
		end.silent = result.answers
		return end, nil
	case result.unasked():
		end.passed = PassedNoSource
		return end, nil
	case failed != nil:
		end.passed, end.said = PassedFailed, failed
		return end, nil
	}
	var alone []seasonEpisode
	for i, e := range result.episodes {
		if !first(e) || !e.found {
			continue
		}
		if offered[i] {
			end.began = true
		} else {
			alone = append(alone, e)
		}
	}
	for _, e := range result.late {
		if first(e) {
			alone = append(alone, e)
		}
	}
	if end.each, err = s.outNow(ctx, alone); err != nil {
		return end, err
	}
	n, err := w.upgradeEach(ctx, better, result.episodes, picks, &end.said)
	end.began = end.began || n > 0
	return end, err
}

// wantBetter are the asks for a better copy of the episodes for which a Search would look
// for one, by their rows: each version has its own copy. Without any none says why that is so.
func (w *Walks) wantBetter(ctx context.Context, held []seasonEpisode) (asks map[int64]searchAsk, none Passed, err error) {
	asks = map[int64]searchAsk{}
	titles := map[core.RatingKey]searchAsk{}
	for _, e := range held {
		ask, asked := titles[e.keep.TitleKey]
		if !asked {
			if ask, err = w.Service.askSearch(ctx, e.keep.TitleKey); err != nil {
				return nil, "", err
			}
			ask.list = true
			titles[e.keep.TitleKey] = ask
		}
		its, there := ask.better[e.keep.ID]
		why, passes := PassedTarget, true
		if !its.reached {
			why, passes = passedFor(its.no)
		}
		switch {
		case there && its.no == nil && !its.reached && w.Better != nil:
			asks[e.keep.ID] = ask
		case its.no != nil && !passes:
			return nil, "", its.no
		default:
			none = cmp.Or(none, why, PassedUnknown)
		}
	}
	return asks, none, nil
}

// betterThan reports whether a release is better, by its name, than the copy that an episode has,
// and may take its place: neither has the episode let it go for a better one, nor is it refused.
type betterThan func(core.Release) (bool, error)

// betterThan is that for e as it is now; held is false if it has no copy.
func (w *Walks) betterThan(ctx context.Context, e seasonEpisode) (_ betterThan, held bool, err error) {
	s := w.Service.Store
	of, err := s.HeldCopies(ctx, []int64{e.keep.ID})
	if err != nil || len(of) == 0 {
		return nil, false, err
	}
	left, err := s.Replaced(ctx, e.keep.ID)
	if err != nil {
		return nil, false, err
	}
	refusals, err := s.Refusals(ctx, e.keep.TitleKey)
	return func(r core.Release) (bool, error) {
		if hash := r.TorrentInfoHash(); hash != "" && (hash == of[0].Content || left[hash]) || refusals.Covers(e.keep.ID, e.keep.TitleKey, r, time.Time{}) {
			return false, nil
		}
		is, err := w.Better(e.title, e.keep.Profile, of[0].Copy, core.KeepCopy{Name: r.Name})
		return is.Better, err
	}, true, err
}

// upgradeEach begins the upgrade of each episode that asks for a better copy, for which the
// search found one: found are those that were better than its copy at the beginning, by the
// rows of the episodes. said is why one could not be compared.
func (w *Walks) upgradeEach(ctx context.Context, asks map[int64]searchAsk, episodes []seasonEpisode, found map[int64][]Pick, said *error) (begun int, err error) {
	s := w.Service.Store
	for _, e := range episodes {
		ask, ok := asks[e.keep.ID]
		if !ok || len(found[e.keep.ID]) == 0 {
			continue
		}
		than, held, err := w.betterThan(ctx, e)
		if err != nil {
			return begun, err
		}
		if !held {
			continue
		}
		var picks []Pick
		for _, p := range found[e.keep.ID] {
			is, err := than(p.release())
			if err != nil {
				Unjudged(said, err)
				break
			}
			if is {
				picks = append(picks, p)
			}
		}
		if len(picks) == 0 {
			continue
		}
		ask.answer = picks
		err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			if _, err := w.Service.OfVersion(e.keep.Slot).actIn(ctx, tx, e.keep.TitleKey, ActionSearch, ask, 0); err != nil {
				return err
			}
			return s.notify(ctx, tx)
		})
		if _, passes := passedFor(err); passes || errors.Is(err, ErrChanged) {
			continue
		} else if err != nil {
			return begun, err
		}
		begun++
	}
	if begun > 0 {
		s.wake(ctx)
	}
	return begun, nil
}

// outNow are the keys of the episodes that are out, each once.
func (s Service) outNow(ctx context.Context, of []seasonEpisode) (keys []core.RatingKey, err error) {
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	for _, e := range of {
		if slices.Contains(keys, e.keep.TitleKey) {
			continue
		}
		if t, err := s.catalogued(ctx, e.keep.TitleKey); err == nil && !t.IsFutureRelease(now) {
			keys = append(keys, e.keep.TitleKey)
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return keys, nil
}

// showTakes reports whether the show at key has what is found for its episodes added by
// itself.
func (s *Store) showTakes(ctx context.Context, key core.RatingKey) (bool, error) {
	k, err := s.Find(ctx, key, ScopeShow, AutoSlot)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	sh, err := s.readShow(ctx, k.ID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return sh.kept && !sh.left && !sh.anew && sh.policy.Auto, err
}

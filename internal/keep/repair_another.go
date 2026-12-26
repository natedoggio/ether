package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A title whose lost torrent cannot be had goes on with another release, once next
// says so. Its loss says another from then on and stays open until its file is
// there again or it is bound to another torrent. Until then the title counts as one
// without a copy for all that finds one: an episode for the turn of its season, and
// any other title for a job of its own, which searches as every job does (JobPutBack
// without a release). Nothing here looks for a release.

// seasonsOf are the seasons that get one of keeps another release: those of a show
// that does something by itself for it, and that can be searched by season.
func (s *Store) seasonsOf(ctx context.Context, keeps []int64) (map[int64]seasonKey, error) {
	out := map[int64]seasonKey{}
	if ok, err := s.applied(ctx, "keep", showReasonsStep, showPassStep, seasonTurnStep); err != nil || !ok {
		return out, err
	}
	shows := map[int64]map[int64]seasonKey{}
	for part := range slices.Chunk(keeps, 256) {
		if err := s.each(ctx, `SELECT m.show_id,k.id,sh.title_key,m.season FROM keep_titles k CROSS JOIN keep_reasons r CROSS JOIN keep_titles sh CROSS JOIN keep_members m
 WHERE k.id IN (`+marks(len(part))+`) AND r.keep_id=COALESCE(k.version_of,k.id) AND r.reason='monitor' AND sh.id=CAST(r.source AS BIGINT) AND sh.scope='show'
 AND m.show_id=sh.id AND m.title_key=k.title_key AND m.season>0
 AND NOT EXISTS(SELECT 1 FROM keep_seasons q WHERE q.show_key=sh.title_key AND q.season=m.season AND q.waits='`+SeasonWaitsNothing+`')`, func(rows *sql.Rows) error {
			var show, keep int64
			var season seasonKey
			err := rows.Scan(&show, &keep, &season.show, &season.season)
			if shows[show] == nil {
				shows[show] = map[int64]seasonKey{}
			}
			shows[show][keep] = season
			return err
		}, anys(part)...); err != nil {
			return nil, err
		}
	}
	for _, show := range slices.Sorted(maps.Keys(shows)) {
		sh, err := s.readShow(ctx, show)
		if err != nil {
			return nil, err
		}
		if sh.left {
			continue
		}
		for part := range slices.Chunk(slices.Sorted(maps.Keys(shows[show])), 256) {
			fills, err := s.filledBy(ctx, sh, part)
			if err != nil {
				return nil, err
			}
			for _, id := range fills {
				out[id] = shows[show][id]
			}
		}
	}
	return out, nil
}

// takeNZBs are those of titles that another release may come to as an NZB: the household
// can save one, and the settings leave the title's version an indexer that has them.
func (s *Store) takeNZBs(ctx context.Context, titles map[int64]*lostTitle, accounts ListAccounts) (map[int64]bool, error) {
	out := map[int64]bool{}
	if accounts.Configured[UsenetProvider] == "" {
		return out, nil
	}
	return out, inChunks(slices.Collect(maps.Keys(titles)), func(in string, args []any) error {
		return s.each(ctx, `SELECT id,slot,profile FROM keep_titles WHERE id`+in, func(rows *sql.Rows) error {
			var id int64
			var slot, profile string
			err := rows.Scan(&id, &slot, &profile)
			out[id] = s.usenetSources(core.KeepAskerFor(slot, profile))
			return err
		}, args...)
	})
}

// seasonFirst are the titles among those of seasons that their season sees to, and no
// job of their own. A season makes one search for all it misses, so where some account
// takes torrents it goes first, and the title's own job, which may
// take an NZB (nzbs), follows once the season has searched for it since the loss and has
// nothing more to do for now, or cannot search because the title's version has no source of
// torrents, or none that can be asked now. A title that may take no NZB has only the season,
// and where there is nothing but Usenet there is only the title's own job.
func (s *Store) seasonFirst(ctx context.Context, seasons map[int64]seasonKey, titles map[int64]*lostTitle, takes bool, nzbs map[int64]bool, now time.Time) (map[int64]bool, error) {
	out := map[int64]bool{}
	var both []int64
	for id := range seasons {
		if out[id] = takes || !nzbs[id]; takes && nzbs[id] {
			both = append(both, id)
		}
	}
	return out, inChunks(both, func(in string, args []any) error {
		if err := s.each(ctx, `SELECT k.id,k.slot,k.profile,COALESCE((SELECT `+unaskedSQL+` FROM keep_season_candidates c
 WHERE c.keep_id=k.id AND c.title_key=k.title_key),0) FROM keep_titles k WHERE k.id`+in, func(rows *sql.Rows) error {
			var id, unasked int64
			var slot, profile string
			err := rows.Scan(&id, &slot, &profile, &unasked)
			has, known := s.seasonSources(core.KeepAskerFor(slot, profile))
			out[id] = (has || !known) && unasked >= 0 && unasked <= ms(now)
			return err
		}, args...); err != nil {
			return err
		}
		// goOn has the counts begin anew when a title goes on.
		searched, err := s.readIDs(ctx, `SELECT c.keep_id FROM keep_season_candidates c JOIN keep_seasons q ON q.show_key=c.show_key AND q.season=c.season WHERE c.searches>0
 AND q.waits IN ('`+SeasonWaitsDue+`','`+SeasonWaitsRelease+`','`+SeasonWaitsNoSource+`','`+SeasonWaitsSends+`','`+SeasonWaitsAccount+`','`+SeasonWaitsIndexer+`','`+SeasonWaitsPin+`') AND c.keep_id`+in, args...)
		for _, id := range searched {
			if t := titles[id]; t != nil && t.loss.why == lossAnother {
				out[id] = false
			}
		}
		return err
	})
}

// lockSeasonsOf locks the rows of seasons in keep_seasons, one after the other in the
// order of their key, and makes those that are missing: a season that had all its
// copies when its show was kept can have none.
func (s *Store) lockSeasonsOf(ctx context.Context, seasons map[int64]seasonKey) error {
	of := slices.SortedFunc(maps.Values(seasons), func(a, b seasonKey) int { return cmp.Or(cmp.Compare(a.show, b.show), cmp.Compare(a.season, b.season)) })
	for _, season := range slices.Compact(of) {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_seasons(show_key,season) VALUES(?,?) ON CONFLICT(show_key,season) DO UPDATE SET marks=keep_seasons.marks`, season.show, season.season); err != nil {
			return err
		}
	}
	return nil
}

// askSeasonsOf has the seasons of keeps looked at now. Their rows are locked.
func (s *Store) askSeasonsOf(ctx context.Context, seasons map[int64]seasonKey, keeps []int64, now time.Time) error {
	asked := map[seasonKey]bool{}
	for _, id := range keeps {
		season := seasons[id]
		if asked[season] {
			continue
		}
		asked[season] = true
		if _, err := s.askSeason(ctx, season, now); err != nil {
			return err
		}
	}
	return nil
}

// cannot is why an account can take nothing back now, "" if it can: it is frozen, takes
// no adds, or cannot be read or has no room. It is the one answer for the account that
// lost a copy and for any other, as far as this server knows (RepairEnv).
func (s *Store) cannot(provider, credential string, frozen, full bool) string {
	env := s.changes.repairs
	switch {
	case frozen:
		return lossFrozen
	case env.TakesAdds != nil && !env.TakesAdds(provider):
		return lossAddsOff
	case full, env.Takers != nil && credential != "" && !slices.Contains(env.Takers(), credential):
		return lossWait
	}
	return ""
}

// takers reports whether some account in use takes adds, and whether one besides that
// of the titles can take something now.
func (s *Store) takers(ctx context.Context, accounts ListAccounts, titles map[int64]*lostTitle, full map[string]time.Time) (some, others bool, err error) {
	if len(accounts.Configured) == 0 {
		return s.changes.repairs.TakesAdds == nil, false, nil
	}
	freezes, err := s.freezes(ctx, accounts.Configured)
	if err != nil {
		return false, false, err
	}
	own, frozen := map[string]bool{}, map[string]bool{}
	for _, t := range titles {
		own[t.provider] = true
	}
	for _, f := range freezes {
		frozen[f.provider] = true
	}
	for provider, credential := range accounts.Configured {
		switch {
		case provider == UsenetProvider:
		case own[provider]:
			some = some || s.cannot(provider, credential, false, false) != lossAddsOff
		case s.cannot(provider, credential, frozen[provider], !full[credential].IsZero()) == "":
			some, others = true, true
		case s.cannot(provider, credential, frozen[provider], false) == "":
			some = true // once it has room
		}
	}
	return some, others, nil
}

// deadUntil is until when a torrent is left out on an account that did not get it
// done; zero if it is not.
func (s *Store) deadUntil(ctx context.Context, account, content string, now time.Time) (time.Time, error) {
	if ok, err := s.applied(ctx, "keep", stallStep); err != nil || !ok {
		return time.Time{}, err
	}
	var until int64
	var why string
	err := s.db.QueryRowContext(ctx, excludedSQL, account, content, ms(now)).Scan(&until, &why)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (Exclusion{Reason: why}).SendOnly() {
		return time.Time{}, nil
	}
	return fromMS(until), err
}

// goingOn is what follows for the titles of a torrent that go on: first are those
// that did not before, begin those that get a job of their own now.
type goingOn struct{ first, begin []lossGoing }

type lossGoing struct {
	*lostTitle
	why      string
	ofSeason bool
}

// searchedSince reports a job that searched for the title by itself since the loss,
// a person's too: no pick, no repair, not the season's and no upgrade, which looked for
// something else. Since a loss that has no
// date is what ran for the title's binding as it is now and did not get the copy.
func (t lostTitle) searchedSince(j Job) bool {
	if _, repairs := j.Repairs(); repairs || j.Kind == JobSeason || j.Kind == JobUpgrade || j.Reason == ReasonPicked {
		return false
	}
	if t.loss.at == 0 {
		return j.BindingRevision == t.Revision && j.Status != JobDone
	}
	return ms(j.UpdatedAt) >= t.loss.at
}

// goOn does what follows for the titles of the torrent h that go on. The rows say
// another already. The caller has the titles and their losses locked, and holds the
// leadership.
func (s *Store) goOn(ctx context.Context, h Hold, account string, on goingOn, now time.Time) error {
	if len(on.first) == 0 && len(on.begin) == 0 {
		return nil
	}
	if slices.ContainsFunc(on.first, func(g lossGoing) bool {
		return slices.Contains([]string{lossFailedCopy, lossSent, lossGivenUp}, g.why)
	}) {
		// Not again there for a time; another account may have it or take it.
		if until, err := s.deadUntil(ctx, account, h.ContentKey, now); err != nil {
			return err
		} else if until.IsZero() {
			if ok, err := s.applied(ctx, "keep", stallStep); err != nil {
				return err
			} else if ok {
				if err := s.exclude(ctx, account, h.ContentKey, attemptFailed, now); err != nil {
					return err
				}
			}
		}
	}
	var events []HistoryEvent
	for _, g := range on.first {
		events = append(events, HistoryEvent{Title: g.TitleKey, Keep: g.KeepID, Event: EventRepairAnother, Result: g.why, Name: h.Name, Size: h.Size})
		if !g.ofSeason {
			continue
		}
		// What was searched for it before the loss was for the copy it had.
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=0,searched_at=0,tries=0,tried_at=0 WHERE keep_id=? AND searched_at<? AND tried_at<?`, g.KeepID, cmp.Or(g.loss.at, ms(now)), cmp.Or(g.loss.at, ms(now))); err != nil {
			return err
		}
	}
	for _, g := range on.begin {
		// It goes on where the last one stopped, whatever came in between.
		j := Job{KeepID: g.KeepID, TitleKey: g.TitleKey, Kind: JobPutBack}
		jobs, err := s.Jobs(ctx, g.KeepID)
		if err != nil {
			return err
		}
		for _, last := range jobs {
			if !g.searchedSince(last) {
				continue
			}
			before := slices.Clone(last.Attempts)
			for i := range before {
				before[i].Counted = false // it has adds of its own, and may ask each account again
			}
			if _, goesOn := attemptsAfter(j.Attempts, before, now); goesOn {
				j.Attempts = before
			} else { // a person's, which began anew
				j.Attempts = append(j.Attempts, before...)
			}
		}
		switch id := g.release(h).ID; {
		case Spent(j.Attempts, id, h.ContentKey):
		case g.loss.cause == lossArticles:
			j.Attempts = append(j.Attempts, Attempt{ReleaseID: id, Outcome: NZBIncomplete})
		case (g.why == lossUnfit || g.loss.why == lossUnfit || g.partly) && !Spent(j.Attempts, id, h.ContentKey):
			j.Attempts = append(j.Attempts, Attempt{ReleaseID: id, Content: h.ContentKey, Outcome: attemptFailed}) // it has nothing for the title, wherever it is
		}
		if _, err := s.addJob(ctx, j); err != nil {
			return err
		}
	}
	return s.record(ctx, now, events...)
}

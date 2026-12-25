package resolver

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// KeepSeason is the season a season search for the episode t would ask for.
// False when there is none to ask: a film, a special (no source can be asked
// for season 0 as a whole), a show whose releases go by date, and an episode
// whose search or numbering the owner wrote by hand.
func (s *Service) KeepSeason(t *core.Title) (int, bool) {
	if t == nil || !t.HasEpisodeNumbering() || t.Season <= 0 || t.Episode <= 0 ||
		t.ManualType != "" || t.AttachedSource || s.EpisodeDateIdentified(t) {
		return 0, false
	}
	return t.Season, true
}

// seasonRequest asks for the whole season of t. It has nothing of the episode
// itself, so every episode of the season asks the same question and shares the
// answer the indexers' cache holds. The names an anime database has for the
// season are not in it: they are never sent, and each episode is ranked by its
// own.
func seasonRequest(t *core.Title) core.SearchRequest {
	req := core.AliasSearchRequest(searchRequestFor(t), core.EpisodeNumber{Season: t.Season})
	req.Anime = t.IsAnime() // else a source that lists only anime is left out
	req.ItemKey, req.ArrEpisodeTVDB, req.AbsoluteEpisode, req.EpisodeTitle = 0, 0, 0, ""
	req.Released = time.Time{}
	return req
}

// ReviewSeasonForKeep sends one season search for the kept episodes of one
// season and ranks its rows, packs and single episodes, for each of them as
// SearchForKeep would. use is given the reviews one by one, in the order of the
// episodes, and none is held here after that: of a long season they are too large to
// be there all at once. An error of use ends the ranking and is returned. Any other
// error is a failure of the whole search; what one episode lacks is in its own
// review.
func (s *Service) ReviewSeasonForKeep(ctx context.Context, episodes []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error {
	if len(episodes) == 0 {
		return core.ErrNotFound
	}
	profiles := make([]string, len(episodes))
	for i, e := range episodes {
		profiles[i] = e.Profile
	}
	var ended error
	err := s.seasonForKeep(ctx, episodes[0].Title, profiles, func(ctx context.Context, rank seasonRank) {
		left := playsFirstFor
		for _, e := range episodes {
			if core.FewRequests(ctx) {
				s.playsFirst(ctx, &left)
			}
			var r core.KeepSeasonReview
			r.Eligible, r.Err = rank(ctx, e.Title, e.Profile, &r.KeepReview)
			if ended = use(r); ended != nil {
				return
			}
		}
	})
	return cmp.Or(err, ended)
}

// playsFirstFor is how long a search in the background waits for Plays in all. Where somebody
// always starts one it goes on after that beside them: other shows wait for it.
const playsFirstFor = 30 * time.Second

// playsFirst waits while a Play starts here, and takes that off left: ranking a long season
// takes minutes of one core, and nobody waits for one in the background.
func (s *Service) playsFirst(ctx context.Context, left *time.Duration) {
	const step = 100 * time.Millisecond
	for ; *left > 0 && s.PlayStarts(); *left -= step {
		select {
		case <-ctx.Done():
			return
		case <-time.After(step):
		}
	}
}

// SearchSeasonForKeep is SearchForKeep with a season search of one source: how
// a release picked from a season's list is found again. The pick is of that
// source's release, so no other could answer it. One that is switched off or
// gone answers with nothing; one that refuses Keep has not answered. A season that can no longer be asked for, as when
// the show turned out to go by date, is searched by episode.
func (s *Service) SearchSeasonForKeep(ctx context.Context, t *core.Title, profile, source string) (rows []core.Release, err error) {
	ctx = core.WithOnlyIndexer(ctx, source)
	if _, ok := s.KeepSeason(t); !ok {
		return s.SearchForKeep(ctx, t, profile)
	}
	failed := s.seasonForKeep(ctx, t, []string{profile}, func(ctx context.Context, rank seasonRank) {
		rows, err = rank(ctx, t, profile, nil)
	})
	return rows, cmp.Or(failed, err)
}

// seasonRank ranks a season search's rows for one of its episodes.
type seasonRank func(context.Context, *core.Title, string, *core.KeepReview) ([]core.Release, error)

// seasonForKeep sends the season search for t's season and hands use a
// function that ranks its rows. The search has keepSearchTime; ranking has
// the caller's time, so a slow source does not cost the last episodes theirs. One
// answer serves episodes of several profiles, so it asks all that one of these may
// use, and each episode takes what its own may. One that its own may not is not missing
// for it.
func (s *Service) seasonForKeep(ctx context.Context, t *core.Title, profiles []string, use func(context.Context, seasonRank)) error {
	if core.ExplicitPlay(ctx) {
		return core.ErrNotFound
	}
	season, ok := s.KeepSeason(t)
	if !ok {
		return core.ErrNotFound
	}
	ctx = keepLane(ctx)
	ctx, _ = core.WithSearchCoverage(ctx)
	ctx, gather, _ := core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	var rows []core.Release
	var answers *core.SourceAnswers
	var incomplete error
	asked, sources := false, s.keepSourcesNow()
	// The sources are asked once, by the first episode whose own release has
	// to be searched for: a season whose episodes are all pinned asks nobody.
	ask := func() {
		if asked {
			return
		}
		asked = true
		search, coverage := core.WithSearchCoverage(ctx)
		if s.indexer != nil {
			req := seasonRequest(t)
			req.Sources = sources(profiles...)
			rows, answers, incomplete = s.askInTime(search, req)
		}
		incomplete = s.keepVerdict(coverage, gather, answers, incomplete)
		rows = seasonRows(rows)
	}
	use(ctx, func(ctx context.Context, e *core.Title, profile string, review *core.KeepReview) ([]core.Release, error) {
		if n, ok := s.KeepSeason(e); !ok || n != season {
			return nil, core.ErrNotFound
		}
		return s.rankSeasonRows(ctx, e, profile, review, normalizedRows, nil, func() ([]core.Release, error) {
			ask()
			own := sources(profile)
			if review != nil && answers != nil {
				review.Answers = answers.For(own)
				review.Silent = answers.Noted() && !review.Answers.Answered()
			}
			if answers != nil && !answers.MissingFor(own) {
				return rows, nil
			}
			return rows, incomplete
		})
	})
	return nil
}

// seasonRows prepares what was found for a whole season, whoever found it. The
// question was for no episode, so nothing a source says of one is its answer, as
// when an add-on is asked for the season's first. The rows are copied: other
// searches can have the same. A size beside the name of a file is that file's, so
// the pack's is not known.
func seasonRows(rows []core.Release) []core.Release {
	rows = slices.Clone(expandReleaseFallbacks(rows))
	for i, r := range rows {
		rows[i] = askedAsPack(r)
		if r.FileName != "" && (r.Info.FullSeason || len(r.Info.Episodes) > 1) {
			rows[i].Size = 0
		}
	}
	return rows
}

// rankSeasonRows ranks what found gives, a season's rows (seasonRows) and why they
// are not all, for one episode of it. normalize and said are as in rankForKeep.
func (s *Service) rankSeasonRows(ctx context.Context, e *core.Title, profile string, review *core.KeepReview, normalize func(core.SearchRequest, []core.Release) []core.Release, said map[string]core.Release, found func() ([]core.Release, error)) ([]core.Release, error) {
	// The episode's own record: what is not known of one episode says nothing
	// about the next.
	ctx, own := core.WithSearchCoverage(ctx)
	return s.rankForKeep(ctx, e, profile, review, normalize, said, func(_ context.Context, search core.SearchRequest) ([]core.Release, func() error) {
		rows, incomplete := found()
		return normalizedRows(search, rows), func() error {
			return errors.Join(incomplete, s.keepVerdict(own, core.SearchGatherFrom(ctx), nil, nil))
		}
	})
}

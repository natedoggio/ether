package keep

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// Feeds asks the household's feeds about a title as if they were one more indexer:
// it answers from the rows that Ether keeps of them, found by the names and IDs of
// the title, and what it finds is judged like the answer to a search. It remembers
// nothing, and causes no request.
type Feeds struct {
	Rows   func(ctx context.Context, keys []string, after *core.FeedPlace, n int) ([]core.FedRelease, *core.FeedPlace, error)
	Titles func(context.Context, []core.RatingKey) ([]core.Title, error)
	// Anime gives the names an anime database has for a show and its parts, and
	// whether they are known at all.
	Anime func(*core.Title) ([]string, bool)
	// Load has those, or what the ranking needs of an episode of one, loaded in
	// the background; nil: they never are.
	Load func(*core.Title)
	// Title is a stored episode, Since are up to n rows that were listed first
	// after a mark, in that order, and PackEpisodes is Service.PackEpisodes.
	Title        func(context.Context, core.RatingKey) (*core.Title, error)
	Since        func(ctx context.Context, after core.FeedMark, n int) ([]core.FeedNews, error)
	PackEpisodes func(ctx context.Context, rows []core.Release, titles []*core.Title) (has []bool, known bool, err error)
	// When says what a title that is kept by itself may be offered now: takes is nil
	// for nothing, and since is KeepSeasonEpisode.HomeSince. Without When it may be
	// all.
	When func(ctx context.Context, t *core.Title) (since time.Time, takes func(core.Release) bool, err error)
	// Later is Service.Later. Without it the feeds bring no NZBs.
	Later func(core.Release) (core.Release, bool)
	Rank  func(ctx context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview
}

const (
	feedPage = 256 // rows read at once
	// fedFor is how long a release is offered after a feed listed it first, as
	// long as the list of a search counts: what did not work until then does not
	// come again with each listing.
	fedFor = 7 * 24 * time.Hour
)

// FedReleases are, for each of asks, the torrents that feeds brought and Keep
// would take for it, best first. asks are one film, or episodes of one show. The
// rows are read once for all of them, to the last one. A torrent counts until
// fedFor after any of its rows was listed first. What cannot be read is an
// error, or the Err of one title, and never an empty answer.
//
// It stops when giveWay says that somebody waits, and returns the answers it has,
// for the first of asks. The others can be asked for again.
func (f *Feeds) FedReleases(ctx context.Context, asks []core.KeepSeasonEpisode, now time.Time, giveWay func() bool) ([]core.KeepSeasonReview, error) {
	if len(asks) == 0 {
		return nil, nil
	}
	root := feedRoot(asks[0].Title)
	for _, ask := range asks {
		if feedRoot(ask.Title) != root {
			return nil, fmt.Errorf("keep: feeds are asked for titles of %d and %d at once", root, feedRoot(ask.Title))
		}
	}
	found, err := f.find(ctx, root, now, giveWay)
	if err != nil || found == nil {
		return nil, err
	}
	return f.rank(ctx, asks, found, giveWay), ctx.Err()
}

// foundRows are the rows that can be of one film or show.
type foundRows struct {
	offered []core.Release  // torrents
	nzbs    []core.Release  // as Later gives them: a season takes them (joinTo)
	private map[string]bool // the torrents that any row says are private, however old it is
	anime   bool
}

// find reads the rows that can be of film or show root; nil if it gave way.
func (f *Feeds) find(ctx context.Context, root core.RatingKey, now time.Time, giveWay func() bool) (*foundRows, error) {
	titles, err := f.Titles(ctx, []core.RatingKey{root})
	if err != nil {
		return nil, err
	}
	if len(titles) != 1 {
		return nil, core.ErrNotFound
	}
	names, known := f.names(&titles[0])
	if !known {
		f.load(&titles[0])
		return nil, errLoading
	}
	var rows []core.FedRelease
	keys := releaseparse.TitleFeedKeys(titles[0].IDs, names)
	for after := (*core.FeedPlace)(nil); ; {
		page, next, err := f.Rows(ctx, keys, after, feedPage)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page...)
		if after = next; after == nil {
			break
		}
		if giveWay() {
			return nil, nil
		}
	}
	found := &foundRows{private: map[string]bool{}, anime: titles[0].IsAnime()}
	for _, r := range rows {
		if hash := r.TorrentInfoHash(); hash != "" && r.Private {
			found.private[hash] = true
		}
	}
	for _, r := range stillOffered(rows, now) {
		if r.Protocol != core.ProtocolUsenet {
			found.offered = append(found.offered, r)
		} else if f.Later != nil {
			if r, ok := f.Later(r); ok {
				found.nzbs = append(found.nzbs, r)
			}
		}
	}
	return found, nil
}

// rank judges the rows for each of asks, as far as it comes.
func (f *Feeds) rank(ctx context.Context, asks []core.KeepSeasonEpisode, found *foundRows, giveWay func() bool) []core.KeepSeasonReview {
	out := f.Rank(ctx, asks, found.offered, giveWay)
	for i := range out {
		if errors.Is(out[i].Err, core.ErrSourceUnavailable) && found.anime {
			f.load(asks[i].Title)
			out[i].Err = errLoading
		}
	}
	return out
}

// errLoading says that something is not known of an anime, and is being loaded.
var errLoading = fmt.Errorf("%w: what is known of an anime is not loaded", core.ErrSourceUnavailable)

func (f *Feeds) load(t *core.Title) {
	if f.Load != nil {
		f.Load(t)
	}
}

// stillOffered are the rows of releases that no feed listed longer than fedFor ago.
func stillOffered(found []core.FedRelease, now time.Time) (rows []core.Release) {
	over := map[string]bool{}
	for _, r := range found {
		if hash := r.TorrentInfoHash(); hash != "" && now.Sub(r.First) >= fedFor {
			over[hash] = true
		}
	}
	for _, r := range found {
		if now.Sub(r.First) < fedFor && !over[r.TorrentInfoHash()] {
			rows = append(rows, r.Release)
		}
	}
	return rows
}

// feedRoot is the title whose names a release of t has.
func feedRoot(t *core.Title) core.RatingKey {
	if t.Type == core.TypeEpisode {
		return t.ShowKey
	}
	return t.Key
}

// names are all that a release of film or show t can have, and whether that is
// known.
func (f *Feeds) names(t *core.Title) ([]string, bool) {
	names := append([]string{t.Title, t.OriginalTitle, t.EnglishTitle}, t.AlternativeTitles...)
	if t.Type != core.TypeShow || !t.IsAnime() {
		return names, true
	}
	parts, known := f.Anime(t)
	return append(names, parts...), known
}

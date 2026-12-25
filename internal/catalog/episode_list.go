package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredEpisodeList reads what is stored of a show's episodes, in the order
// the household sees the show in, with specials and episodes still to air. It
// asks no metadata provider, starts no refresh, and takes the same number of
// queries for a show of any length. What the provider counts and the episodes
// are read in one snapshot: a season that is written meanwhile is seen as it
// was before or as it is after, never half of each.
func (c *Catalog) StoredEpisodeList(ctx context.Context, show core.RatingKey) (core.EpisodeList, error) {
	return c.storedEpisodeList(ctx, show, true)
}

// PlainEpisodeList is StoredEpisodeList without the episodes of other orders that are
// the same (Same), which cost more than all the rest.
func (c *Catalog) PlainEpisodeList(ctx context.Context, show core.RatingKey) (core.EpisodeList, error) {
	return c.storedEpisodeList(ctx, show, false)
}

func (c *Catalog) storedEpisodeList(ctx context.Context, show core.RatingKey, same bool) (core.EpisodeList, error) {
	if show.Kind() != core.KindShow {
		return core.EpisodeList{}, core.ErrNotFound
	}
	// The order and the list need only the show's own row.
	t, err := c.bareStoredTitle(ctx, show)
	if err != nil {
		return core.EpisodeList{}, err
	}
	if t.Adult {
		return core.EpisodeList{}, core.ErrNotFound
	}
	effective, err := c.effectiveEpisodeOrder(ctx, t)
	if err != nil {
		return core.EpisodeList{}, err
	}
	out := core.EpisodeList{Show: t.Key, Title: t.Title, Year: t.Year, Order: effective.Order,
		Ended: strings.EqualFold(t.Status, "Ended") || strings.EqualFold(t.Status, "Canceled")}
	tx, err := c.beginEpisodeList(ctx)
	if err != nil {
		return core.EpisodeList{}, err
	}
	defer tx.Rollback()
	return c.readEpisodeList(ctx, tx, t, out, same)
}

// LoadSeasons loads those of a show's seasons that were never published, in the
// order the household sees the show in, waits for them, and returns how many are
// published now. One that was published costs no request here, however old it is
// or however many episodes it lacks. A season that fails keeps none of the others
// back. One that the show's stored list of seasons does not have is passed over.
func (c *Catalog) LoadSeasons(ctx context.Context, show core.RatingKey, seasons []int) (loaded int, err error) {
	if show.Kind() != core.KindShow {
		return 0, core.ErrNotFound
	}
	t, err := c.bareStoredTitle(ctx, show)
	if err != nil {
		return 0, err
	}
	if t.Adult {
		return 0, core.ErrNotFound
	}
	effective, err := c.effectiveEpisodeOrder(ctx, t)
	if err != nil {
		return 0, err
	}
	placed, own, err := c.neverPublished(ctx, t, effective.Order, seasons)
	if err != nil || len(placed)+len(own) == 0 {
		return 0, err
	}
	for _, season := range placed {
		if ctx.Err() == nil {
			err = errors.Join(err, c.ensureOrderSeason(ctx, t, effective.Order, season))
		}
	}
	if c.TMDBConfigured() {
		errs := make([]error, len(own))
		slots := make(chan struct{}, seasonLoads)
		var loads sync.WaitGroup
		for i, season := range own {
			slots <- struct{}{}
			loads.Go(func() {
				defer func() { <-slots }()
				if ctx.Err() == nil {
					_, errs[i] = c.fetchSeason(ctx, t.IDs.TMDB, season)
				}
			})
		}
		loads.Wait()
		err = errors.Join(err, errors.Join(errs...))
	}
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}
	// Counted also when ctx is over: some were stored before.
	still, stillOwn, unread := c.neverPublished(context.WithoutCancel(ctx), t, effective.Order, seasons)
	if unread != nil {
		return 0, errors.Join(err, unread)
	}
	return len(placed) + len(own) - len(still) - len(stillOwn), err
}

// neverPublished are those of a show's seasons that its order's provider lists
// (placed), and those that the catalogue has a header of its own of, without
// one of them ever having been published.
func (c *Catalog) neverPublished(ctx context.Context, show *core.Title, order core.EpisodeOrder, seasons []int) (placed []orderSeason, own []int, err error) {
	if providerLayout(show, order) {
		listed, _, err := readOrderManifest(ctx, c.db, show.Key, order)
		if err != nil {
			return nil, nil, err
		}
		for _, s := range listed {
			if s.fetched <= 0 && slices.Contains(seasons, s.Season) {
				placed = append(placed, s)
			}
		}
		if !addsSpecials(show, order) || !slices.Contains(seasons, 0) {
			return placed, nil, nil
		}
		seasons = []int{0}
	}
	counts := map[int]seasonCount{}
	if _, err := c.canonicalSeasonCounts(ctx, c.db, show.Key, counts); err != nil {
		return nil, nil, err
	}
	for _, season := range seasons {
		if n, there := counts[season]; there && !n.published {
			own = append(own, season)
		}
	}
	return placed, own, nil
}

// beginEpisodeList starts a transaction whose reads all see one state.
func (c *Catalog) beginEpisodeList(ctx context.Context) (*sql.Tx, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if store.DialectOf(c.db) == store.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return c.db.BeginTx(ctx, opts)
}

// readEpisodeList adds the seasons and the episodes to a list, read from db
// alone.
func (c *Catalog) readEpisodeList(ctx context.Context, db identityQueryDB, t *core.Title, out core.EpisodeList, same bool) (core.EpisodeList, error) {
	counts, listed, err := c.seasonCounts(ctx, db, t, out.Order)
	if err != nil {
		return core.EpisodeList{}, err
	}
	if counts == nil {
		// Of an order that was never loaded nothing is known, the
		// catalogue's specials included: it may number them elsewhere.
		return out, nil
	}
	out.Listed = listed
	if err := c.listEpisodes(ctx, db, t, &out); err != nil {
		return core.EpisodeList{}, err
	}
	stored := map[int]int{}
	for _, e := range out.Episodes {
		stored[e.Season]++
	}
	out.Seasons = listedSeasons(counts, stored)
	if same {
		out.Same, err = c.sameEpisodes(ctx, db, t, out.Order)
	}
	return out, err
}

// seasonCount is what a provider's list tells of a season.
type seasonCount struct {
	episodes  int
	published bool // the season was written to the end
}

// whole is the one rule for a season being all there: it was published, and
// the episodes its provider counts are stored. A season without a count, such
// as one that was only announced, is never known to be whole.
func (n seasonCount) whole(stored int) bool {
	return n.published && n.episodes > 0 && stored >= n.episodes
}

// listedSeasons are the seasons that are counted, or stored without a header, by how
// many episodes of each are stored.
func listedSeasons(counts map[int]seasonCount, stored map[int]int) []core.ListedSeason {
	out := make([]core.ListedSeason, 0, len(counts))
	for season, n := range counts {
		out = append(out, core.ListedSeason{Season: season, Count: max(n.episodes, 0), Whole: n.whole(stored[season]),
			Empty: n.published && n.episodes <= 0 && stored[season] == 0})
	}
	for season := range stored {
		if _, counted := counts[season]; !counted {
			out = append(out, core.ListedSeason{Season: season})
		}
	}
	slices.SortFunc(out, func(a, b core.ListedSeason) int { return cmp.Compare(a.Season, b.Season) })
	return out
}

// seasonCounts is what is known of the seasons of a show in an order, and
// whether they are all it has; nil for an order that was never loaded.
func (c *Catalog) seasonCounts(ctx context.Context, db identityQueryDB, show *core.Title, order core.EpisodeOrder) (counts map[int]seasonCount, listed bool, err error) {
	counts, listed, err = c.ownSeasonCounts(ctx, db, show, order)
	if counts != nil && addsSpecials(show, order) {
		counts[0] = seasonCount{} // nobody counts both
	}
	return counts, listed, err
}

// ownSeasonCounts is seasonCounts without what is added of TMDB's.
func (c *Catalog) ownSeasonCounts(ctx context.Context, db identityQueryDB, show *core.Title, order core.EpisodeOrder) (counts map[int]seasonCount, listed bool, err error) {
	counts = map[int]seasonCount{}
	if !providerLayout(show, order) {
		listed, err = c.canonicalSeasonCounts(ctx, db, show.Key, counts)
		return counts, listed, err
	}
	seasons, loaded, err := readOrderManifest(ctx, db, show.Key, order)
	if err != nil || loaded == 0 {
		return nil, false, err
	}
	for _, s := range seasons {
		counts[s.Season] = seasonCount{s.EpisodeCount, s.fetched > 0}
	}
	return counts, true, nil
}

// addsSpecials reports whether TMDB's specials are added to those of another
// provider's order.
func addsSpecials(show *core.Title, order core.EpisodeOrder) bool {
	return providerLayout(show, order) && order.Source != core.MetadataTMDB && show.IDs.TMDB > 0 && !show.Key.Allocated()
}

// canonicalSeasonCounts reads the headers of the catalogue's own seasons, and
// whether they are all that the show's details count: seasons numbered by year
// are counted and never stored. A header that only a TVDB order left behind is
// none of them.
func (c *Catalog) canonicalSeasonCounts(ctx context.Context, db identityQueryDB, show core.RatingKey, counts map[int]seasonCount) (listed bool, err error) {
	var counted, regular int
	err = db.QueryRowContext(ctx, `SELECT CASE WHEN detail=1 THEN child_count ELSE 0 END FROM catalog_titles WHERE key=?`, show).Scan(&counted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	rows, err := db.QueryContext(ctx, `SELECT season,child_count,detail FROM catalog_titles`+c.indexedBy("catalog_titles_show_seasons")+`
 WHERE show_key=? AND type='season' AND key<3900000000000000 AND NOT (tmdb_id=0 AND tvdb>0)`, show)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var season int
		var n seasonCount
		if err := rows.Scan(&season, &n.episodes, &n.published); err != nil {
			return false, err
		}
		counts[season] = n
		if season > 0 {
			regular++
		}
	}
	return counted > 0 && regular >= counted, rows.Err()
}

// episodeListQuery reads the episodes of an order as the calendar scopes
// them, each with the date the title page shows (episodeDateSQL). Two things
// that share the date's column are told apart: a lock is given by its own
// value, and a recorded release that stands in for a missing date is no date.
func (c *Catalog) episodeListQuery(show *core.Title, order core.EpisodeOrder) (string, []any) {
	scope, args := episodeScope([]core.RatingKey{show.Key}, map[core.RatingKey]showOrder{show.Key: {title: *show, order: order}})
	// Another provider's plain date is given as it is: the cast of one that is
	// no date would fail the whole list on PostgreSQL.
	provider, handDate := "''", "''"
	if order.Source == core.MetadataManual {
		provider, handDate = "'manual'", "e.air_date"
	}
	member, last := "", []any(nil)
	if !providerLayout(show, order) {
		order = core.EpisodeOrder{} // the catalogue's own names and numbers
		// As on the title page: not what a withdrawn season left behind.
		member, last = " AND "+c.canonicalEpisodeMembership("t", "?"), []any{show.Key}
	}
	date, _ := c.episodeDateSQL(provider, handDate, "e.uses_layout=0")
	return scope + `SELECT e.key,e.season,e.episode,COALESCE(own.absolute,0),
 CASE WHEN own.title<>'' AND named.key IS NULL THEN own.title ELSE t.title END,
 CASE WHEN ` + provider + `<>'manual' AND COALESCE(p.air_ts,0)=0 AND r.earliest_ts=t.released_ts THEN NULL ELSE ` + date + ` END,
 CASE WHEN e.uses_layout=1 THEN e.air_date ELSE '' END,COALESCE(d.value,''),r.earliest_ts,t.manual_type,t.tmdb_id,t.tvdb,t.imdb,
 CASE WHEN own.episode_key IS NULL THEN 1 ELSE 0 END
 ` + scopedEpisodeTitles + episodeDateLockJoin + `
 LEFT JOIN catalog_title_overrides named ON named.key=t.key AND named.field='title'
 LEFT JOIN catalog_episode_provider_air p ON p.key=t.key AND e.uses_layout=0
 LEFT JOIN catalog_episode_release r ON r.key=t.key
 LEFT JOIN catalog_order_episodes own ON own.show_key=e.show_key AND own.provider=? AND own.order_kind=?
  AND own.season=e.season AND own.episode=e.episode AND own.episode_key=e.key
 WHERE t.key=e.key AND t.adult=0` + member + ` ORDER BY e.season,e.episode,e.key`, slices.Concat(args, []any{order.Source, order.Kind}, last)
}

func (c *Catalog) listEpisodes(ctx context.Context, db identityQueryDB, show *core.Title, out *core.EpisodeList) error {
	query, args := c.episodeListQuery(show, out.Order)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	adds := addsSpecials(show, out.Order)
	for rows.Next() {
		var e core.ListedEpisode
		var stamp, playable sql.NullInt64
		var plain, lock, manual string
		if err := rows.Scan(&e.Key, &e.Season, &e.Episode, &e.Absolute, &e.Title, &stamp, &plain, &lock, &playable, &manual, &e.IDs.TMDB, &e.IDs.TVDB, &e.IDs.IMDB, &e.Beside); err != nil {
			return err
		}
		switch {
		case lock != "":
			if e.AirDate, err = lockedReleaseDate(lock); err != nil {
				return err
			}
		case stamp.Valid:
			e.AirDate = time.Unix(stamp.Int64, 0).UTC()
		case plain != "":
			e.AirDate = metadataDate(plain)
			e.Unread = e.AirDate.IsZero()
		}
		if playable.Valid {
			e.PlayableAt = time.Unix(playable.Int64, 0).UTC()
		}
		e.Manual, e.Beside = manual != "", e.Beside && adds && e.Season == 0
		out.Episodes = append(out.Episodes, e)
	}
	return rows.Err()
}

// lockedReleaseDate reads the stored value of a locked release date: the
// timestamp, and 1 if a timestamp of zero is a date (see lockedColumns).
func lockedReleaseDate(raw string) (time.Time, error) {
	var v []int64
	if err := json.Unmarshal([]byte(raw), &v); err != nil || len(v) == 0 {
		return time.Time{}, cmp.Or(err, core.ErrUnsupported)
	}
	if v[0] == 0 && (len(v) < 2 || v[1] != 1) {
		return time.Time{}, nil
	}
	// The zero time is how a manual title stores that it has no date.
	return time.Unix(v[0], 0).UTC(), nil
}

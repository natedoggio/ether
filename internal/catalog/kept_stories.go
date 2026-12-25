package catalog

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// StoredStories reads the stored episodes among keys with their providers'
// ids and their show, numbered in the order the show is shown in. One that this
// order does not have has only its show. It asks no provider, and any other key is
// left out.
func (c *Catalog) StoredStories(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	var out []core.Title
	for part := range store.Chunks(keys, 200) {
		where, args := c.keyMembership("key", false, part)
		rows, err := c.db.QueryContext(ctx, `SELECT key,type,show_key,tmdb_id,tvdb,imdb,season,episode FROM catalog_titles WHERE type='episode' AND `+where, args...)
		if err != nil {
			return nil, err
		}
		batch := make([]core.Title, 0, len(part))
		for rows.Next() {
			var t core.Title
			if err := rows.Scan(&t.Key, &t.Type, &t.ShowKey, &t.IDs.TMDB, &t.IDs.TVDB, &t.IDs.IMDB, &t.Season, &t.Episode); err != nil {
				rows.Close()
				return nil, err
			}
			batch = append(batch, t)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if err := c.ProjectEpisodeTitles(ctx, batch); err != nil {
			return nil, err
		}
		shown, err := c.inOrder(ctx, batch)
		if err != nil {
			return nil, err
		}
		for i, t := range batch {
			if !shown[t.Key] {
				batch[i] = core.Title{Key: t.Key, ShowKey: t.ShowKey}
			}
		}
		out = append(out, batch...)
	}
	return out, nil
}

// inOrder are those of the episodes at keys that the order of their show has, for
// shows that another order than the catalogue's own numbers.
func (c *Catalog) inOrder(ctx context.Context, titles []core.Title) (map[core.RatingKey]bool, error) {
	orders, out := map[core.RatingKey]core.EpisodeOrder{}, map[core.RatingKey]bool{}
	var keys []core.RatingKey
	for i := range titles {
		t := &titles[i]
		if t.EpisodeOrder == tmdbAired && !t.ShowKey.Allocated() {
			out[t.Key] = true
			continue
		}
		// TMDB's specials are shown beside those of another provider's order.
		if t.EpisodeOrder.Source != core.MetadataTMDB && !t.ShowKey.Allocated() && !t.Key.Allocated() && t.Key.Season() == 0 {
			out[t.Key] = true
		}
		orders[t.Key], keys = t.EpisodeOrder, append(keys, t.Key)
	}
	for part := range store.Chunks(keys, 200) {
		where, args := c.keyMembership("episode_key", false, part)
		rows, err := c.db.QueryContext(ctx, `SELECT episode_key,provider,order_kind FROM catalog_order_episodes WHERE `+where, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			var order core.EpisodeOrder
			if err := rows.Scan(&key, &order.Source, &order.Kind); err != nil {
				rows.Close()
				return nil, err
			}
			out[key] = out[key] || orders[key] == order
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// StoredLayout is CachedEpisodeLayout with, for each season, whether it is
// known to be all there (seasonCount.whole), and with the episodes of other orders
// that are the same (sameEpisodes). keyed says that the season in an episode's key
// is its season.
func (c *Catalog) StoredLayout(ctx context.Context, show core.RatingKey) (l EpisodeLayout, whole map[int]bool, keyed bool, err error) {
	l, _, err = c.CachedEpisodeLayout(ctx, show)
	if err != nil {
		return l, nil, false, err
	}
	t, err := c.bareStoredTitle(ctx, show)
	if err != nil {
		return l, nil, false, err
	}
	counts, _, err := c.seasonCounts(ctx, c.metadataReader(ctx), t, l.Order)
	if err != nil {
		return l, nil, false, err
	}
	stored := map[int]int{}
	for _, e := range l.Episodes {
		stored[e.Season]++
	}
	whole = make(map[int]bool, len(l.Seasons))
	for season := range l.Seasons {
		whole[season] = counts[season].whole(stored[season])
	}
	l.Same, err = c.sameEpisodes(ctx, c.metadataReader(ctx), t, l.Order)
	return l, whole, !providerLayout(t, l.Order), err
}

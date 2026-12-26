package resolver

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// OfferedForKeep ranks rel, a torrent or an NZB that an earlier search found, for a version of
// t by the stored profile, as SearchForKeep and a season search rank what they find: with
// the same gates, blocks, pins and limits. The row for t is among those returned
// if Keep would take it, by its torrent: a strict pin of the same one gives the
// pinned row, and the library can give its own, each with what rel says of it. One that may
// not come to the version any more (KeepMayCome) is none. No indexer is asked. rel can come as it was ranked for
// an episode: it is judged as the whole torrent, with the title IDs its source
// reported (its target has them), and gets t's own target.
func (s *Service) OfferedForKeep(ctx context.Context, t *core.Title, as core.KeepAsker, rel core.Release) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	pin, pinned := s.strictPinFor(t.Key)
	if pinned && !s.sameOffer(pin.Release, rel) {
		return nil, nil // the pin chooses another
	}
	if _, known := core.FindProfile(s.qualityCfg().Profiles, as.Profile); known && !s.KeepMayCome(t.Key, as, rel) {
		return nil, nil
	}
	ctx, stop := context.WithTimeout(keepLane(ctx), keepSearchTime)
	defer stop()
	ctx, _ = core.WithSearchCoverage(ctx)
	ctx, _, _ = core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	if rel.Target != nil && rel.TitleIDs == (core.IDs{}) {
		rel.TitleIDs = rel.Target.ReportedIDs
	}
	rel.Indexer = cmp.Or(rel.Indexer, s.indexerName(rel.IndexerID))
	rel = askedAsPack(rel)
	core.NotePrivate(ctx, []core.Release{rel})
	said := offers{}
	said.add(s, rel)
	rows, err := s.rankForKeep(ctx, t, as, nil, normalizedRows, said, func(_ context.Context, search core.SearchRequest) ([]core.Release, func() error) {
		return normalizedRows(search, []core.Release{rel}), func() error { return nil }
	})
	if pinned && err == core.ErrKeepUnranked && !core.SearchCoverageFrom(ctx).MissingEvidence() {
		return nil, nil // the pinned one is this release, and does not fit
	}
	return rows, err
}

// indexerName is what the enabled indexer id is called, by which rules know it.
func (s *Service) indexerName(id string) string {
	name, _ := s.enabledIndexer(id)
	return name
}

// enabledIndexer reports whether the indexer id is there and switched on, and what it is
// called. Of a list that cannot say so every one is.
func (s *Service) enabledIndexer(id string) (name string, on bool) {
	dir, ok := s.indexer.(core.IndexerDirectory)
	if !ok {
		return "", true
	}
	for _, ix := range dir.EnabledIndexers() {
		if ix.IndexerID == id {
			return ix.Indexer, true
		}
	}
	return "", false
}

// KeepMayCome is the one rule for whether rel may still be got for title key in a version, by
// the settings as they are now: its kind, and the indexer that listed it, which has to be there
// and switched on. Of a release without an indexer, and of what the library has, only the kind
// counts. A strict pin is a person's choice, whatever the sources are. It reads memory only.
func (s *Service) KeepMayCome(key core.RatingKey, as core.KeepAsker, rel core.Release) bool {
	if pin, ok := s.strictPinFor(key); ok && s.sameOffer(pin.Release, rel) {
		return true
	}
	p, ok := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	if !ok {
		return false
	}
	rule := s.keepRule(p, as.Version)
	if rel.IndexerID == "" || rel.IndexerID == vault.IndexerID {
		return rule.policy.Takes(rel.Protocol)
	}
	name, on := s.enabledIndexer(rel.IndexerID)
	rel.Indexer = cmp.Or(name, rel.Indexer)
	return on && rule.takes(rel)
}

// offerName is the one name of a release, whoever lists it: a torrent's hash, the key of a stored
// NZB, or what its indexer calls an NZB, without the keys that a link of it can carry
// (Options.NZBOffer). A release without one, "", is like no other.
func (s *Service) offerName(r core.Release) string {
	if hash := r.TorrentInfoHash(); hash != "" || r.Protocol != core.ProtocolUsenet {
		return hash
	}
	if key := vault.KeyOf(r); key != "" {
		return core.NZBOffer(vault.IndexerID, string(key))
	}
	indexer, name := r.IndexerID, cmp.Or(r.GUID, r.NZBURL, r.ID)
	if s.nzbOffer != nil {
		indexer, name = s.nzbOffer(r)
	}
	return core.NZBOffer(indexer, name)
}

// sameOffer reports that two releases are one (offerName).
func (s *Service) sameOffer(a, b core.Release) bool {
	name := s.offerName(a)
	return name != "" && name == s.offerName(b)
}

// offers are releases that somebody lists, by their names (offerName).
type offers map[string]core.Release

// add has r among them. Of two that are one the first stays, unless only the other is private.
func (o offers) add(s *Service, r core.Release) {
	name := s.offerName(r)
	if had, twice := o[name]; name != "" && (!twice || r.Private && !had.Private) {
		o[name] = r
	}
}

// StoredForKeep ranks what the library has for a version of t by the stored profile, as
// SearchForKeep ranks it among what it finds. No indexer is asked.
func (s *Service) StoredForKeep(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	ctx, stop := context.WithTimeout(keepLane(ctx), keepSearchTime)
	defer stop()
	ctx, _ = core.WithSearchCoverage(ctx)
	ctx, _, _ = core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	return s.rankForKeep(ctx, t, as, nil, s.normalizeSearchResults, nil, func(context.Context, core.SearchRequest) ([]core.Release, func() error) {
		return nil, func() error { return nil }
	})
}

// KeepBars reports whether title key cannot have rel now, whoever asks: a strict pin
// chooses another release, or Ether found rel to be of no use. It says nothing of what
// persons block: only KeptRefused does, and Keep asks it with what it knows of the copy
// (keep.Refusals). It reads memory only.
func (s *Service) KeepBars(key core.RatingKey, rel core.Release) bool {
	if pin, ok := s.strictPinFor(key); ok && !s.sameOffer(pin.Release, rel) {
		return true
	}
	return s.markedByEther(rel)
}

// RankFedForKeep ranks rows, all that feeds brought and that can be of these
// titles, for each of them: for an episode as ReviewSeasonForKeep ranks what a
// search for its season found, for a film as ReviewForKeep does, but without the
// library's. It causes no request at all. Where the ranking would need one the
// title's Err says so, which is not the same as nothing: core.ErrSourceUnavailable
// if numbers or names of an anime are not loaded yet, another for good if a rule of
// a plugin counts. Only a row
// whose year or ID is not the title's, and would have to be asked about, is left
// out alone, unless a search asked before. Between two titles it asks giveWay
// whether somebody waits, and returns what it has.
func (s *Service) RankFedForKeep(ctx context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview {
	if core.ExplicitPlay(ctx) {
		return nil
	}
	ctx = keepLane(core.WithLocalResponse(ctx))
	ctx, _, _ = core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	core.NotePrivate(ctx, rows)
	rows = seasonRows(rows)
	var out []core.KeepSeasonReview
	for i, t := range titles {
		if ctx.Err() != nil || i > 0 && giveWay() {
			break
		}
		var review core.KeepSeasonReview
		review.Eligible, review.Err = s.rankFed(ctx, t, rows, &review.KeepReview)
		out = append(out, review)
	}
	return out
}

// errPluginRanking says that the feeds have no answer, now or later.
var errPluginRanking = errors.New("a plugin has a say in the ranking, and is not asked")

func (s *Service) rankFed(ctx context.Context, e core.KeepSeasonEpisode, rows []core.Release, review *core.KeepReview) ([]core.Release, error) {
	t := e.Title
	if t == nil {
		return nil, core.ErrNotFound
	}
	if _, ok := s.KeepSeason(t); !ok && t.Type != core.TypeMovie {
		return nil, core.ErrNotFound
	}
	p, ok := core.FindProfile(s.qualityCfg().Profiles, e.Profile)
	if ok && usesPluginRanking(p) {
		return nil, errPluginRanking
	}
	pin, pinned := s.strictPinFor(t.Key)
	// Two feeds can list one torrent, and one of them may be left out. The pinned
	// release may come from any.
	rule := s.keepRule(p, e.Version)
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool {
		return !rule.takes(r) && !(pinned && s.sameOffer(pin.Release, r))
	})
	brought := offers{}
	for _, r := range rows {
		brought.add(s, r)
	}
	if pinned {
		if _, ok := brought[s.offerName(pin.Release)]; !ok {
			review.Strict = true
			return nil, nil // it chooses another
		}
	}
	ctx, stop := context.WithTimeout(ctx, keepSearchTime)
	defer stop()
	ctx, coverage := core.WithSearchCoverage(core.WithHomeSince(ctx, e.HomeSince))
	ranked, err := s.rankSeasonRows(ctx, t, e.KeepAsker, review, nil, brought, func() ([]core.Release, error) { return rows, nil })
	if review.Strict && err == core.ErrKeepUnranked && !coverage.MissingEvidence() {
		return nil, nil // the pinned one is among them, and does not fit
	}
	// The pin can be another by now.
	ranked = slices.DeleteFunc(ranked, func(r core.Release) bool {
		name := s.offerName(r)
		_, ok := brought[name]
		return !ok && (review.Strict || name != "")
	})
	for i := range ranked {
		ranked[i].Private = ranked[i].Private || brought[s.offerName(ranked[i])].Private
	}
	return ranked, err
}

// LoadAnimeNames has what the ranking of t, an anime show or an episode of one,
// needs of the anime databases loaded in the background, as a search of Keep does
// that misses it. It asks no indexer.
func (s *Service) LoadAnimeNames(t *core.Title) {
	if s.animeIDs == nil || s.bgCtx == nil || t == nil {
		return
	}
	req := searchRequestFor(t)
	if t.Type == core.TypeShow {
		order := t.EpisodeOrder.Normalized()
		req = core.SearchRequest{Type: core.TypeEpisode, IDs: t.IDs, Anime: true, Season: 1, Episode: 1, EpisodeSource: order.Source, EpisodeOrder: order}
	}
	if req.AnimeEpisode() {
		s.enqueueSeaDexMapping(true, seaDexLookupKey(req), req)
	}
}

// KeepAnimeNames are the names an anime database has for show t and its parts, in
// the order by air date, from memory. known is false while they are not loaded.
func (s *Service) KeepAnimeNames(t *core.Title) (names []string, known bool) {
	memory, ok := s.animeIDs.(interface {
		EntriesMemory(core.SearchRequest) ([]animemap.Entry, uint64)
	})
	if !ok || t == nil {
		return nil, s.animeIDs == nil
	}
	order := t.EpisodeOrder.Normalized()
	if order.Kind != core.OrderAired {
		return nil, true // its parts are those of the order by air date
	}
	entries, loaded := memory.EntriesMemory(core.SearchRequest{Type: core.TypeEpisode, IDs: t.IDs, Anime: true, Season: 1, Episode: 1, EpisodeSource: order.Source, EpisodeOrder: order})
	for _, e := range entries {
		if episodic(e) {
			names = append(names, e.Names...)
		}
	}
	return names, loaded != 0
}

// AnimeNamesHeld is KeepAnimeNames for a question that must miss no name: in every order of
// the episodes, since the names do not depend on it, with those of its films and specials, and from a map that is out of date or
// was only read from the disk. known is false when there is no map at all.
func (s *Service) AnimeNamesHeld(t *core.Title) (names []string, known bool) {
	cached, ok := s.animeIDs.(interface {
		EntriesCached(core.SearchRequest) ([]animemap.Entry, uint64)
	})
	if !ok || t == nil {
		return nil, s.animeIDs == nil
	}
	entries, loaded := cached.EntriesCached(core.SearchRequest{Type: core.TypeEpisode, IDs: t.IDs, Anime: true, Season: 1, Episode: 1})
	for _, e := range entries {
		names = append(names, e.Names...)
	}
	return names, loaded != 0
}

// KnownForKeep is rel, a torrent or a stored NZB that somebody else says is t's, as a row for t: with
// t's own target, by which its file is chosen, unless its name is another season's. The profile has no say in it: nobody
// chooses it, it is there. ok is false if the title cannot
// have it now (KeepBars). An error says that it cannot tell the title's numbers yet; what
// of an anime is not loaded is loaded in the background then. It asks nobody.
func (s *Service) KnownForKeep(ctx context.Context, t *core.Title, rel core.Release) (_ core.Release, ok bool, _ error) {
	if t == nil || core.ExplicitPlay(ctx) || rel.TorrentInfoHash() == "" && vault.KeyOf(rel) == "" {
		return core.Release{}, false, nil
	}
	ctx, coverage := core.WithSearchCoverage(keepLane(ctx))
	rel = askedAsPack(rel)
	rows := normalizedRows(s.numberedRequest(ctx, s.searchRequest(ctx, t), true), []core.Release{rel})
	if coverage.MissingEvidence() {
		s.LoadAnimeNames(t)
		return core.Release{}, false, core.ErrSourceUnavailable
	}
	if len(rows) != 1 || s.KeepBars(t.Key, rows[0]) {
		return core.Release{}, false, nil
	}
	rows[0].InfoHash = rel.TorrentInfoHash()
	return rows[0], true, nil
}

package debrid

import (
	"context"
	"slices"
	"strings"
)

// keepCachedAsk is how many hashes TorBox takes in one question.
const keepCachedAsk = 100

// keepSaysCached reports that the service itself says that it holds hash cached: by what it
// answered before, as long as such an answer is believed, or now. The others that the caller
// may ask for next, also, are in the same question. It is asked with Keep's own requests, and
// what it answers is remembered like every answer of its check. No answer is no: the release
// then waits as if it had to be downloaded. So does a torrent that the service packs into one
// file, which it does not name here (zipOnlyCheckBlindProvider).
func (s *Service) keepSaysCached(ctx context.Context, e *entry, k *keepKnown, hash string, also []string) bool {
	cfg := e.config()
	if !keepPolicies[cfg.Kind].saysCached {
		return false
	}
	said := func(hash string) (cached, known bool) {
		cached, known, _ = s.knownFor(ctx, cfg.ID, hash)
		return cached, known
	}
	hash = strings.ToLower(hash)
	if cached, known := said(hash); known {
		return cached
	}
	ask := []string{hash}
	for _, h := range also {
		if h = strings.ToLower(h); len(ask) < keepCachedAsk && isInfoHashV1(h) && !slices.Contains(ask, h) {
			if _, known := said(h); !known {
				ask = append(ask, h)
			}
		}
	}
	var says map[string]bool
	if err := s.keepRead(ctx, e, k, func(ctx context.Context) (err error) {
		says, err = e.p.CheckCached(ctx, ask)
		return err
	}); err != nil {
		return false
	}
	for _, h := range ask {
		if cached, answered := says[h]; answered {
			s.noteCached(ctx, e, h, cached)
		}
	}
	return says[hash]
}

// noteCached remembers what the service said of its cache of hash.
func (s *Service) noteCached(ctx context.Context, e *entry, hash string, cached bool) {
	s.persistTorrentVerdicts(ctx, []torrentVerdict{s.rememberVerdict(e.config().ID, hash, cached, !cached && zipOnlyCheckThreshold(e.p) > 0, -1)})
}

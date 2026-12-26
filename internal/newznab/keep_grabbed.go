package newznab

import (
	"context"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/vault"
)

// postID is the ID that the address of a post ends with or names, "" for none: indexers write a
// post down by either.
func postID(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	q := u.Query()
	for _, name := range []string{"id", "guid"} {
		if id := q.Get(name); id != "" {
			return bareGUID(id)
		}
	}
	if id := strings.TrimSuffix(path.Base(u.Path), ".nzb"); path.Ext(id) == "" {
		return bareGUID(strings.Trim(id, "/"))
	}
	return ""
}

// StoredGrabs are the NZBs in the vault that can be the posts which a Sonarr or Radarr grabbed,
// by the GUIDs that it wrote down. That is only where to look: two indexers can have one ID for
// different posts, so all of them are taken that the house has for Usenet. A GUID that is no
// address is any indexer's, and nobody looks for it. It asks no indexer. The answer has those of
// each GUID at its place. A GUID may not be written down: it can hold a key.
func (m *Manager) StoredGrabs(ctx context.Context, guids []string) ([][]vault.Key, error) {
	out := make([][]vault.Key, len(guids))
	stored, ok := m.opts.Vault.(vault.AliasPage)
	if !ok {
		return out, nil
	}
	var from []*Client
	for _, cl := range m.Clients() { // also one that is switched off now
		if cfg := cl.Config(); !cfg.IsTorrent() && !cfg.UsesBackend() {
			from = append(from, cl)
		}
	}
	aliases := make([][]vault.Alias, len(guids))
	for i, address := range guids {
		if !strings.Contains(address, "://") {
			continue
		}
		for _, guid := range []string{address, postID(address)} {
			for _, cl := range from {
				if guid != "" {
					aliases[i] = append(aliases[i], vault.Alias{Indexer: cl.indexerID(), ID: releaseID(cl.indexerID(), guid, "")})
				}
			}
		}
	}
	keys, err := stored.PlayableUnder(ctx, slices.Concat(aliases...))
	if err != nil {
		return nil, err
	}
	for i := range guids {
		for _, a := range aliases[i] {
			if key := keys[a]; key != "" && !slices.Contains(out[i], key) {
				out[i] = append(out[i], key)
			}
		}
	}
	return out, nil
}

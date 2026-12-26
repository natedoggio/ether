package newznab

import (
	"context"
	"net/url"
	"path"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// grabbedFrom says of which of Ether's indexers a post is that a Sonarr or Radarr grabbed, by
// what that wrote down: the GUID, if it is an address, is one of the indexer's site; a bare one
// is only an ID, which another indexer can have as well, so the post's page has to be one of
// the site, and to name it. Nobody goes by the name of an indexer. None: it is not known, as
// for one that Ether has through a Prowlarr or Hydra. It is more than one if the household has
// an indexer twice. Neither the GUID nor the page may be written down: they can hold a key.
func (m *Manager) grabbedFrom(guid, page string) (out []*Client) {
	at := guid
	if !strings.Contains(guid, "://") {
		if at = page; guid == "" || grabbedID(page) != grabbedID(guid) {
			return nil
		}
	}
	for _, cl := range m.Clients() { // also one that is switched off now
		if cfg := cl.Config(); !cfg.UsesBackend() && sameSite(cfg.URL, at) {
			out = append(out, cl)
		}
	}
	return out
}

// grabbedID is the bare ID that a GUID or the address of a post's page names.
func grabbedID(s string) string {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "://") {
		return bareGUID(s)
	}
	u, err := url.Parse(s)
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

// sameSite reports whether two addresses are of one registered domain, or of one host if that
// has none.
func sameSite(a, b string) bool {
	x, err1 := url.Parse(a)
	y, err2 := url.Parse(b)
	if err1 != nil || err2 != nil || x.Hostname() == "" || y.Hostname() == "" {
		return false
	}
	one, err1 := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(x.Hostname()))
	two, err2 := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(y.Hostname()))
	if err1 != nil || err2 != nil {
		return strings.EqualFold(x.Host, y.Host)
	}
	return one == two
}

// StoredGrabs are the NZBs in the vault that Ether itself got of the posts that a Sonarr or
// Radarr grabbed, each from the very indexer of the grab (grabbedFrom). It asks no indexer.
// grabs are GUIDs with their pages, and the answer has those of each at its place.
func (m *Manager) StoredGrabs(ctx context.Context, grabs [][2]string) ([][]vault.Key, error) {
	out := make([][]vault.Key, len(grabs))
	stored, ok := m.opts.Vault.(vault.AliasPage)
	if !ok {
		return out, nil
	}
	aliases := make([][]vault.Alias, len(grabs))
	for i, g := range grabs {
		for _, cl := range m.grabbedFrom(g[0], g[1]) {
			for _, guid := range []string{g[0], grabbedID(g[0])} {
				if guid != "" {
					r := core.Release{Protocol: core.ProtocolUsenet, IndexerID: cl.indexerID(), GUID: guid, ID: releaseID(cl.indexerID(), guid, "")}
					aliases[i] = append(aliases[i], cl.releaseAliases(r, cl.legacyNZBIDs(nzbReleaseIDs(r)))...)
				}
			}
		}
	}
	keys, err := stored.PlayableUnder(ctx, slices.Concat(aliases...))
	if err != nil {
		return nil, err
	}
	for i := range grabs {
		for _, a := range aliases[i] {
			if key := keys[a]; key != "" && !slices.Contains(out[i], key) {
				out[i] = append(out[i], key)
			}
		}
	}
	return out, nil
}

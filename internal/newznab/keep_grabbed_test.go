package newznab

import (
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Whatever is stored under the address of a post, or under the ID in it, can be the post: which of
// them it is, and whether one is at all, nobody can tell here.
func TestStoredGrabs(t *testing.T) { eachGrabStore(t, grabStores, storedGrabs) }

func storedGrabs(t *testing.T, h *grabHouse) {
	h.cfg.APIKey = "topsecretkey"
	house := func(id, url string, on bool) config.Indexer {
		c := h.cfg
		c.ID, c.Name, c.URL, c.Enabled = id, id, url, on
		return c
	}
	lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: h.db})
	if err != nil {
		t.Fatal(err)
	}
	const news, other, manager = "https://api.news.example", "https://other.example", "http://10.1.2.3:9696/4"
	torrents := house("torrents", "https://torrents.example", true)
	torrents.Protocol = "torrent"
	m := NewManager(h.db, []config.Indexer{house("news", news, true), house("other", other, true), house("off", "https://off.example", false), house("manager", manager, true),
		torrents}, Options{Vault: lib, Now: h.now})
	t.Cleanup(m.Close)
	posts := 0
	put := func(indexer, guid string) vault.Key {
		t.Helper()
		posts++
		key, err := lib.Put(t.Context(), vault.PutRequest{Release: core.Release{ID: releaseID(indexer, guid, ""), IndexerID: indexer, Name: "Movie.2020.1080p.WEB-DL"}, NZB: []byte(strings.ReplaceAll(playableNZB, "@", strings.Repeat("x", posts)+"@"))})
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	const address = "https://news.example/details/a1b2?apikey=topsecretkey"
	whole, bare, same := put("news", address), put("news", "1337"), put("other", "1337")
	off, managed := put("off", "https://off.example/details/9"), put("manager", "https://elsewhere.example/details/7")
	put("torrents", "1337")
	for _, tc := range []struct {
		name, guid string
		want       []vault.Key
	}{
		{"an address", address, []vault.Key{whole}},
		{"an address whose post is known by its ID", "https://news.example/details/1337#comments", []vault.Key{bare, same}},
		{"an address with a query", "https://news.example/show.php?id=1337", []vault.Key{bare, same}},
		{"an ID alone", "1337", nil},
		{"one that a manager has", "https://elsewhere.example/details/7", []vault.Key{managed}},
		{"one that is switched off", "https://off.example/details/9", []vault.Key{off}},
		{"an address that is not stored", "https://news.example/details/zz", nil},
		{"nothing", "", nil},
	} {
		if got, err := m.StoredGrabs(t.Context(), []string{"none", tc.guid}); err != nil || len(got) != 2 || got[0] != nil || !slices.Equal(got[1], tc.want) {
			t.Errorf("%s: %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}

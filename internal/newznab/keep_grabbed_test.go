package newznab

import (
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Which of Ether's indexers a grab came from is told by the site that its GUID or, for a bare
// one, its page is of, and never by the ID alone. Of the stored NZBs only that indexer's count.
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
	m := NewManager(h.db, []config.Indexer{house("news", news, true), house("other", other, true), house("off", "https://off.example", false), house("manager", manager, true),
		house("twice", "https://twice.example", true), house("twice2", "https://www.twice.example", true)}, Options{Vault: lib, Now: h.now})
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
	whole, bare := put("news", address), put("news", "1337")
	put("other", "1337")
	put("manager", "1337")
	put("manager", "https://elsewhere.example/details/7")
	off := put("off", "https://off.example/details/9")
	one, two := put("twice", "55"), put("twice2", "55")
	for _, tc := range []struct {
		name, guid, page string
		want             []vault.Key
	}{
		{"an address of the indexer's site", address, "", []vault.Key{whole}},
		{"an address whose post is known by its ID", "https://news.example/details/1337", "", []vault.Key{bare}},
		{"an ID with its page", "1337", "https://news.example/details/1337#comments", []vault.Key{bare}},
		{"an ID with its page's query", "1337", "https://news.example/show.php?id=1337", []vault.Key{bare}},
		{"an ID alone, though only stored ones have it", "1337", "", nil},
		{"an ID with the page of another site", "1337", "https://elsewhere.example/details/1337", nil},
		{"an ID with the page of another post", "1337", "https://news.example/details/1", nil},
		{"an ID of a manager with the page of the site", "-1337", "https://news.example/details/1337", nil},
		{"an address of a site that is not here", "https://elsewhere.example/details/7", "", nil},
		{"an address that is not stored", "https://news.example/details/zz", "", nil},
		{"one that is switched off", "https://off.example/details/9", "", []vault.Key{off}},
		{"an indexer that is here twice", "https://twice.example/details/55", "", []vault.Key{one, two}},
		{"nothing", "", "", nil},
	} {
		if got, err := m.StoredGrabs(t.Context(), [][2]string{{"none", ""}, {tc.guid, tc.page}}); err != nil || len(got) != 2 || got[0] != nil || !slices.Equal(got[1], tc.want) {
			t.Errorf("%s: %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}

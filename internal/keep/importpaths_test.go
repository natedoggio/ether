package keep

import (
	"encoding/json"
	"slices"
	"testing"
)

// A path in an import is written down as it was read, or not at all: with a part masked it would be the
// name of something else. A folder of films or shows makes no path an address with a key in it.
func TestPathsOfAnImportAreWhole(t *testing.T) {
	for path, kept := range map[string]bool{
		"/data/series/Show/Season 1/x.mkv":             true,
		"/movie/A/B/c.mkv":                             true,
		"/live/A/B/c.mkv":                              true,
		"/data/Movie/series/A/B/c.mkv":                 true,
		`C:\series\A\B\c.mkv`:                          true,
		"C:/series/A/B/c.mkv":                          true,
		"/tv/A & B/c+d=50%.mkv":                        true,
		"http://box/series/me/secret/1.mkv":            false,
		"box/series/me/secret/1.mkv":                   false, // no path from the top
		"/play/http://box/movie/me/secret/1.mkv":       false,
		"/data/series/A/B/c.mkv?apikey=topsecretkey12": false,
		"/data/series/ek1_topsecret/B/c.mkv":           false,
		"/data/ether-admin-topsecret/c.mkv":            false,
		"/movie/A/B&token=topsecret/c.mkv":             false,
	} {
		data, err := json.Marshal(ImportCopy{From: []string{path}, At: []string{path}})
		if err != nil {
			t.Fatal(err)
		}
		var got ImportCopy
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		var want []string
		if kept {
			want = []string{path}
		}
		if !slices.Equal(got.From, want) || !slices.Equal(got.At, want) {
			t.Errorf("%s: from %q, at %q", path, got.From, got.At)
		}
	}
	// A name of a release or a download is no path.
	data, err := json.Marshal(ImportCopy{Name: "/movie/me/secret/1.mkv", Download: "/movie/me/secret/1.mkv"})
	if err != nil || string(data) != `{}` {
		t.Errorf("%s, %v", data, err)
	}
}

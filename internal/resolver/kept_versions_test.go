package resolver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A copy was judged when Keep took it, for whichever version: what refuses such a release
// now refuses none that the title is kept with, be it the first version's or a further one's.
func TestOwnCopyOfAnyVersion(t *testing.T) {
	first, further, other := strings.Repeat("a", 40), "", strings.Repeat("c", 40)
	for _, tc := range []struct {
		name  string
		hash  string // of the release that is judged
		takes func(t *testing.T, contents func(core.RatingKey) []string) bool
	}{
		{"a film before its home release", hashTop, func(t *testing.T, contents func(core.RatingKey) []string) bool {
			setup := filmSetup()
			early := newFilm(time.Now().Add(10 * 24 * time.Hour))
			setup.title = &early
			w := newKeptWorld(t, setup)
			s := w.resolver(nil, &fakeIndexer{}, func(o *Options) { o.KeptContents = contents })
			res, err := s.Resolve(core.WithExplicitPlay(w.ctx), core.ResolveRequest{Title: w.title, Client: webCaps()})
			return err == nil && res != nil && strings.EqualFold(res.Release.InfoHash, hashTop)
		}},
		{"a namesake", lanternRow("r", "", 8000).InfoHash, func(t *testing.T, contents func(core.RatingKey) []string) bool {
			the, beast := beastFilm(1, "The Beast", 2023), beastFilm(2, "Beast", 2022)
			s := beasts(t, Options{KeptContents: contents}, the, beast)
			return playTakes(t, s, the, lanternRow("r", "Beast.2022.1080p.BluRay.x264-GRP", 8000)) == 1
		}},
		{"an episode posted early", lanternRow("old", "", 1).InfoHash, func(t *testing.T, contents func(core.RatingKey) []string) bool {
			s := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), testCfg(), Options{KeptContents: contents,
				SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
			defer s.Close()
			title := newLanterns(1)
			var trace Trace
			ranked, _, err := s.rankCandidates(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()}, s.searchRequest(t.Context(), title), SelectProfile(s.qualityCfg(), webCaps(), nil),
				[]core.Release{withParsed(lanternPosted("old", "Paper.Lanterns.S01E01.1080p.BluRay.x264-OLD", oldShowPosted))}, &trace, "")
			if err != nil {
				t.Fatal(err)
			}
			return len(ranked) == 1
		}},
	} {
		further = tc.hash
		for name, kept := range map[string]struct {
			with  []string
			takes bool
		}{
			"nothing":                 {nil, false},
			"others":                  {[]string{first, other}, false},
			"it as the first version": {[]string{further, other}, true},
			"it as a further version": {[]string{first, further}, true},
			"it as the only version":  {[]string{further}, true},
		} {
			t.Run(tc.name+", kept with "+name, func(t *testing.T) {
				if got := tc.takes(t, func(core.RatingKey) []string { return kept.with }); got != kept.takes {
					t.Errorf("taken %t", got)
				}
			})
		}
	}
}

// What a title's page says about its choices is of the copies it was kept with then.
func TestChoicesFollowTheCopiesOfVersions(t *testing.T) {
	early := newFilm(time.Now().Add(10 * 24 * time.Hour))
	kept := []string{"a"}
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{KeptContents: func(core.RatingKey) []string { return kept }})
	defer s.Close()
	key := func() [32]byte {
		k, err := s.detailVariantKey(core.ResolveRequest{Title: &early, Client: webCaps()}, 5, true)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	one := key()
	if kept = []string{"a", "b"}; key() == one {
		t.Error("a further version got its copy, and the choices are those from before")
	}
	if kept = []string{"a"}; key() != one {
		t.Error("the same copy, and another key")
	}
}

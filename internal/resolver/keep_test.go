package resolver

import (
	"context"

	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/lane"
)

type keepIndex struct {
	*fakeIndexer
	t           *testing.T
	finished    bool
	torrentOnly bool
}

func (i *keepIndex) Search(ctx context.Context, q core.SearchRequest) ([]core.Release, error) {
	if lane.Of(ctx).Lane != lane.BackgroundKept || core.IndexerPurpose(ctx) != core.IndexerPurposeKeep {
		i.t.Fatal("wrong priority")
	}
	i.torrentOnly = core.TorrentOnlySearch(ctx)
	return i.fakeIndexer.Search(ctx, q)
}
func (i *keepIndex) FetchNZB(context.Context, core.Release) ([]byte, error) { panic("unexpected grab") }
func (i *keepIndex) FinishSearch(ctx context.Context, _ core.SearchRequest, _ []core.Release, _ *core.SearchGather) {
	ask, charged := core.CacheHintSearchPurpose(ctx)
	if ask || charged || lane.Decide(lane.Of(ctx), lane.SearchHints, lane.PluginProvider) != lane.No {
		i.t.Fatal("Keep allowed to reserve Play hints")
	}
	i.finished = true
}
func TestKeepSearch(t *testing.T) {
	releases := consoleReleases()
	for i, r := range releases {
		releases[i] = torrent(r)
		releases[i].InfoHash = fmt.Sprintf("%040x", i+1)
	}
	releases = append(releases, rel("nzb", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000))
	idx := &keepIndex{fakeIndexer: &fakeIndexer{releases: releases}, t: t}
	s := New(idx, nil, nil, testCfg(), Options{})
	defer s.Close()
	ctx := t.Context()
	for _, tc := range []struct {
		profile, id string
		ok          bool
	}{
		{"1080p", "hd", true}, {"1080p", "uhd", false}, {"4K", "uhd", true}, {"4K", "sd720", false}, {"1080p", "cam", false}, {"1080p", "nzb", false},
	} {
		rows, err := s.SearchForKeep(ctx, matrixTitle(), core.KeepAsker{Profile: tc.profile})
		if err != nil || !idx.finished || slices.ContainsFunc(rows, func(r core.Release) bool { return r.ID == tc.id }) != tc.ok {
			t.Errorf("%+v: %v %v", tc, err, idsForKeep(rows))
		}
	}
	if _, err := s.SearchForKeep(ctx, matrixTitle(), core.KeepAsker{Profile: "deleted"}); err == nil {
		t.Fatal("missing profile")
	}
	if _, err := s.Block(ctx, BlockRequest{ReleaseID: "hd", Name: "blocked"}, ""); err != nil {
		t.Fatal(err)
	}
	rows, err := s.SearchForKeep(ctx, matrixTitle(), core.KeepAsker{Profile: "1080p"})
	if err != nil || slices.Contains(idsForKeep(rows), "hd") {
		t.Fatal(err, idsForKeep(rows))
	}
}
func idsForKeep(rs []core.Release) []string {
	var ids []string
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestKeepSearchEpisode(t *testing.T) {
	wanted := torrent(rel("pack", "Boundary.Bay.S01.720p.BluRay.x264-GRP", 10000))
	wanted.InfoHash = "bcde0123456789abcdef0123456789abcdef0123"
	wrong := torrent(rel("other", "Boundary.Bay.S02.720p.BluRay.x264-GRP", 10000))
	hidden := torrent(rel("private", "Boundary.Bay.S01.1080p.BluRay.x264-X", 12000))
	hidden.Private = true
	hidden.InfoHash = "bbbc0123456789abcdef0123456789abcdef0123"
	idx := &keepIndex{fakeIndexer: &fakeIndexer{releases: []core.Release{wrong, hidden, wanted}}, t: t}
	// No playback service: the search must never enter cache probing or acquisition.
	s := New(debrid.NewIndexer(idx, nil), nil, nil, testCfg(), Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
	defer s.Close()
	rows, err := s.SearchForKeep(t.Context(), episodeTitle(), core.KeepAsker{Profile: "1080p"})
	// A private torrent ranks as it does for Play; its privacy is recorded.
	if err != nil || len(rows) != 2 || !rows[0].Private || rows[0].Target == nil || rows[0].Target.Episode != 3 || rows[0].Target.PackID != "private" ||
		rows[1].Target == nil || rows[1].Target.Episode != 3 || rows[1].Target.PackID != "pack" || !core.PrivateHashSeen(hidden.InfoHash) {
		t.Fatal(err, idsForKeep(rows))
	}
}

// An owner's block for a title holds for Keep as it does for Play: by the release's ID,
// by its pack's and by its torrent, whichever of them a row has, and by the name of a
// stored copy.
func TestKeepGoesByTheTitlesBlocks(t *testing.T) {
	const name = "Boundary.Bay.S01.720p.BluRay.x264-GRP"
	hash, other := "bcde0123456789abcdef0123456789abcdef0123", "bbbc0123456789abcdef0123456789abcdef0123"
	pack := torrent(rel("pack", name, 10000))
	pack.InfoHash = hash
	free := torrent(rel("free", "Boundary.Bay.S01.720p.BluRay.x264-OTHER", 10000))
	free.InfoHash = other
	idx := &keepIndex{fakeIndexer: &fakeIndexer{releases: []core.Release{pack, free}}, t: t}
	s := New(debrid.NewIndexer(idx, nil), nil, nil, testCfg(), Options{SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return false, nil }})
	defer s.Close()
	title := episodeTitle()
	rows, err := s.SearchForKeep(t.Context(), title, core.KeepAsker{Profile: "1080p"})
	if err != nil || len(rows) != 2 {
		t.Fatal(err, idsForKeep(rows))
	}
	found := rows[slices.IndexFunc(rows, func(r core.Release) bool { return r.InfoHash == hash })]
	if found.ID == "pack" || found.Target == nil || found.Target.PackID != "pack" {
		t.Fatalf("no episode of a pack: %+v", found)
	}
	packOnly := core.Release{ID: "row", Protocol: core.ProtocolTorrent, Target: &core.ReleaseTarget{PackID: "vault-bt:" + hash}}
	for _, tc := range []struct {
		name  string
		id    string
		block titleBlock
		found bool // the block holds for the row that the search finds
		pack  bool // for a row that has only the library's ID of the pack
		named bool // for the name
	}{
		{"the row's own ID", found.ID, titleBlock{}, true, false, false},
		{"the pack's ID", "pack", titleBlock{}, true, false, false},
		{"the torrent, from another source", "elsewhere", titleBlock{torrent: "bt:" + hash}, true, true, false},
		{"the library's ID of it", "vault-bt:" + hash, titleBlock{torrent: "bt:" + hash}, true, true, false},
		{"the name of a stored copy", "elsewhere", titleBlock{name: name}, false, false, true},
		{"another torrent", "elsewhere", titleBlock{name: "Another", torrent: "bt:" + strings.Repeat("9", 40)}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.mu.Lock()
			s.titleBlocks = map[core.RatingKey]map[string]titleBlock{title.Key: {tc.id: tc.block}}
			s.mu.Unlock()
			rows, err := s.SearchForKeep(t.Context(), title, core.KeepAsker{Profile: "1080p"})
			if has := slices.ContainsFunc(rows, func(r core.Release) bool { return r.InfoHash == hash }); err != nil || has == (tc.found || tc.named) || len(rows) == 0 {
				t.Errorf("a search has it %v: %v %v", has, idsForKeep(rows), err)
			}
			nameless := found
			nameless.Name = ""
			if got := s.KeptRefused(title.Key, nameless, time.Time{}); got != tc.found {
				t.Errorf("the row is refused %v", got)
			}
			if got := s.KeptRefused(title.Key, packOnly, time.Time{}); got != tc.pack {
				t.Errorf("the row with the pack's ID alone is refused %v", got)
			}
			if got := s.KeptRefused(title.Key, core.Release{Name: strings.ToUpper(name)}, time.Time{}); got != tc.named {
				t.Errorf("the name is refused %v", got)
			}
			if s.KeptRefused(title.Key+1, found, time.Time{}) || s.KeptRefused(title.Key+1, packOnly, time.Time{}) || s.KeepBars(title.Key, found) {
				t.Error("refused for another title, or barred for this one by something else")
			}
		})
	}
}

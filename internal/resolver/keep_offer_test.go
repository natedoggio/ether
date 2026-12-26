package resolver

import (
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// A release a season search found is ranked again as it was then, for the
// episode it was found for and for another, and no source is asked.
func TestOfferedForKeep(t *testing.T) {
	pack := lanternRow("pack", "Paper.Lanterns.S02.1080p.WEB-DL.H264-GRP", 20000)
	several := lanternRow("several", "Paper.Lanterns.S01-S03.1080p.WEB-DL.H264-GRP", 60000)
	one := lanternRow("single1", "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", 2000)
	private := lanternRow("private", "Paper.Lanterns.S02.1080p.BluRay.x264-GRP", 30000)
	private.Private = true
	uhd := lanternRow("uhd", "Paper.Lanterns.S02.2160p.WEB-DL.H265-GRP", 90000)
	wrong := lanternRow("wrongseason", "Paper.Lanterns.S03.1080p.WEB-DL.H264-GRP", 20000)
	other := lanternRow("othershow", "Harbor.Lights.S02.1080p.WEB-DL.H264-GRP", 20000)
	// What only the source says decides: whose release it is, and its language.
	named := lanternRow("named", "Lampions.S02.1080p.WEB-DL.H264-GRP", 20000)
	named.TitleIDs = core.IDs{TVDB: 9077}
	conflict := lanternRow("conflict", "Paper.Lanterns.S02.1080p.WEB-DL.H264-OTHER", 20000)
	conflict.TitleIDs = core.IDs{TVDB: 1}
	dual := lanternRow("dual", "Paper.Lanterns.S02.DUAL.1080p.WEB-DL.H264-GRP", 20000)
	dual.SourceLanguage = "pt-BR"
	all := []core.Release{pack, several, one, private, uhd, wrong, other, named, conflict, dual}
	s, idx := seasonService(t, all...)
	episodes := []*core.Title{lanternEpisode(2, 1), lanternEpisode(2, 3)}
	// What a season's job carries of a row, for the episode of its list.
	carried := func(r core.Release) core.Release {
		return core.Release{Protocol: core.ProtocolTorrent, IndexerID: r.IndexerID, ID: r.ID, InfoHash: r.TorrentInfoHash(), Name: r.Name, Size: r.Size, Private: r.Private, SourceLanguage: r.SourceLanguage, Target: r.Target}
	}
	found := map[string][2]*core.Release{}
	for i, title := range episodes {
		rows, err := s.SearchSeasonForKeep(t.Context(), title, core.KeepAsker{Profile: "1080p"}, "idx")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			at := found[r.Name]
			at[i] = &r
			found[r.Name] = at
		}
	}
	for name, n := range map[string]int{pack.Name: 2, several.Name: 2, one.Name: 1, private.Name: 2, uhd.Name: 0, wrong.Name: 0, other.Name: 0} {
		have := 0
		for _, r := range found[name] {
			if r != nil {
				have++
			}
		}
		if have != n {
			t.Fatalf("%s is in %d lists, want %d", name, have, n)
		}
	}
	idx.asked = nil
	for _, r := range all {
		offer := carried(r)
		offer.Target = &core.ReleaseTarget{Season: 2, Episode: 1, ReportedIDs: r.TitleIDs} // no list has it, but one would say so
		for _, at := range found[r.Name] {
			if at != nil {
				offer = carried(*at)
			}
		}
		for i, title := range episodes {
			rows, err := s.OfferedForKeep(t.Context(), title, core.KeepAsker{Profile: "1080p"}, offer)
			if err != nil {
				t.Fatal(r.Name, err)
			}
			want := found[r.Name][i]
			if want == nil {
				if len(rows) != 0 {
					t.Errorf("%s: taken for episode %d", r.Name, title.Episode)
				}
				continue
			}
			if len(rows) != 1 || rows[0].ID != want.ID || rows[0].IndexerID != want.IndexerID || rows[0].Private != want.Private || rows[0].Size != want.Size || !reflect.DeepEqual(rows[0].Target, want.Target) {
				t.Errorf("%s, episode %d: %+v, want %+v", r.Name, title.Episode, rows, *want)
			}
		}
	}
	offer := carried(*found[pack.Name][0])
	refused := func(name string) {
		t.Helper()
		if rows, err := s.OfferedForKeep(t.Context(), episodes[0], core.KeepAsker{Profile: "1080p"}, offer); err != nil || len(rows) != 0 {
			t.Errorf("%s: %v %v", name, names(rows), err)
		}
	}
	if err := s.setTitleBlock(t.Context(), episodes[0], pack.ID, pack.Name, true, nil); err != nil {
		t.Fatal(err)
	}
	refused("blocked")
	if err := s.setTitleBlock(t.Context(), episodes[0], pack.ID, pack.Name, false, nil); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.OfferedForKeep(t.Context(), episodes[0], core.KeepAsker{Profile: "1080p"}, offer); err != nil || len(rows) != 1 {
		t.Fatalf("unblocked: %v %v", names(rows), err)
	}
	if _, err := s.PinWithFallback(t.Context(), episodes[0].Key, "", *found[several.Name][0], "", false); err != nil {
		t.Fatal(err)
	}
	refused("another one is pinned")
	if !s.KeepBars(episodes[0].Key, offer) || s.KeepBars(episodes[1].Key, offer) {
		t.Error("the pin of the first episode counts wrongly")
	}
	// The same torrent, pinned as another source lists it.
	same := *found[pack.Name][0]
	same.ID, same.IndexerID = "elsewhere", "idx-b"
	if _, err := s.PinWithFallback(t.Context(), episodes[0].Key, "", same, "", false); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.OfferedForKeep(t.Context(), episodes[0], core.KeepAsker{Profile: "1080p"}, offer); err != nil || len(rows) != 1 || rows[0].TorrentInfoHash() != offer.InfoHash {
		t.Errorf("itself pinned: %+v %v", rows, err)
	}
	if s.KeepBars(episodes[0].Key, offer) {
		t.Error("barred by its own pin")
	}
	if err := s.setTitleBlock(t.Context(), episodes[0], pack.ID, pack.Name, true, nil); err != nil {
		t.Fatal(err)
	}
	refused("itself pinned, and blocked")
	if s.KeepBars(episodes[0].Key, offer) {
		t.Error("barred by a block, which is asked for otherwise")
	}
	// The pin does not make it fit: that is an answer, not a missing one.
	large := *found[pack.Name][0]
	large.Name = uhd.Name
	if _, err := s.PinWithFallback(t.Context(), episodes[0].Key, "", large, "", false); err != nil {
		t.Fatal(err)
	}
	refused("pinned, but does not fit")
	if _, err := s.OfferedForKeep(t.Context(), episodes[1], core.KeepAsker{Profile: "deleted"}, offer); err != ErrUnknownProfile {
		t.Errorf("a missing profile: %v", err)
	}
	if _, err := s.OfferedForKeep(core.WithExplicitPlay(t.Context()), episodes[1], core.KeepAsker{Profile: "1080p"}, offer); err != core.ErrNotFound {
		t.Errorf("for a Play: %v", err)
	}
	if len(idx.asked) != 0 {
		t.Errorf("asked %+v", idx.asked)
	}
	// A pinned NZB bars every other one, and none by another name of the same.
	posting := core.Release{Protocol: core.ProtocolUsenet, ID: "x", IndexerID: "news", GUID: "one", Name: several.Name}
	if _, err := s.PinWithFallback(t.Context(), episodes[1].Key, "", posting, "", false); err != nil {
		t.Fatal(err)
	}
	third := posting
	third.GUID = "two"
	if posting.ID = "y"; s.KeepBars(episodes[1].Key, posting) || !s.KeepBars(episodes[1].Key, third) || !s.KeepBars(episodes[1].Key, offer) {
		t.Error("the pin of an NZB counts wrongly")
	}
}

// An NZB found earlier is ranked again as a torrent is, and keeps how it is asked for.
func TestOfferedNZBForKeep(t *testing.T) {
	s, idx := seasonService(t)
	s.keepMayFetch = func(core.Release) bool { return true }
	title := lanternEpisode(2, 1)
	offer := core.Release{Protocol: core.ProtocolUsenet, IndexerID: "news", ID: "one", GUID: "guid-one", NZBURL: "https://news.example/get?id=one",
		Name: "Paper.Lanterns.S02E01.1080p.WEB-DL.H264-GRP", Size: 2000 << 20, Private: true}
	offered := func(name string, want bool) (row core.Release) {
		t.Helper()
		rows, err := s.OfferedForKeep(t.Context(), title, core.KeepAsker{Profile: "1080p"}, offer)
		if err != nil || len(rows) != 0 != want {
			t.Fatalf("%s: %+v %v", name, rows, err)
		}
		if want && (rows[0].GUID != offer.GUID || rows[0].NZBURL != offer.NZBURL || rows[0].IndexerID != "news" || !rows[0].Private) {
			t.Errorf("%s: %+v", name, rows[0])
		}
		if want {
			row = rows[0]
		}
		return row
	}
	offered("no providers", false)
	s.keepUsenet = func() bool { return true }
	ranked, addressed := offered("found", true), offer
	offer.GUID, offer.NZBURL, offer.ContentID = "", "", "nzb:saved"
	if row := offered("saved, without its address", true); row.ContentID != offer.ContentID || row.ID != offer.ID {
		t.Errorf("saved: %+v", row)
	}
	offer = addressed
	pin := func(r core.Release) {
		t.Helper()
		if _, err := s.PinWithFallback(t.Context(), title.Key, "", r, "", false); err != nil {
			t.Fatal(err)
		}
	}
	other := offer
	other.ID, other.GUID = "two", "guid-two"
	pin(other)
	offered("another NZB is pinned", false)
	pin(lanternRow("torrent", offer.Name, 2000))
	offered("a torrent is pinned", false)
	pin(ranked)
	offered("itself pinned", true)
	if len(idx.asked) != 0 {
		t.Errorf("asked %+v", idx.asked)
	}
}

// A rule goes by the name of an indexer, which is not written down with what a search of
// it or a feed found: it is the name that the indexer has now.
func TestOfferedForKeepByIndexer(t *testing.T) {
	for _, tc := range []struct {
		action, name string
		want         bool
	}{
		{"require", "Tracker", true}, {"require", "Special", false}, {"avoid", "Tracker", false}, {"avoid", "Special", true},
	} {
		h := newSourceHouse(t, func(c *config.Config) { c.Keep.Enabled = true })
		h.profile(func(p *core.QualityProfile) { p.ReleaseRules = plainRule(tc.action, "indexer", tc.name) })
		h.titles["tor"] = "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP"
		found, err := h.SearchForKeep(t.Context(), matrixTitle(), core.KeepAsker{Profile: "1080p"})
		if err != nil || len(found) == 1 != tc.want {
			t.Fatalf("%s %s: found %+v %v", tc.action, tc.name, found, err)
		}
		offer := core.Release{Protocol: core.ProtocolTorrent, IndexerID: "tor", ID: "one", InfoHash: strings.Repeat("a", 40), Name: h.titles["tor"], Size: 8e9}
		rows, err := h.OfferedForKeep(t.Context(), matrixTitle(), core.KeepAsker{Profile: "1080p"}, offer)
		if err != nil || len(rows) == 1 != tc.want {
			t.Errorf("%s %s: offered %+v %v", tc.action, tc.name, rows, err)
		}
	}
}

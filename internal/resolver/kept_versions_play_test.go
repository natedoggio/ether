package resolver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// versionsWorld is a film with copies in the library and on an account, and a node that
// says of an open what the test wants.
type versionsWorld struct {
	*testing.T
	db     *sql.DB
	lib    vault.Store
	title  *core.Title
	copies []keep.Held
	opens  map[string]string // by the slot: "slow", "fails"; else it opens
	opened []string
	inner  *fakeIndexer
	mu     sync.Mutex
	notes  []string
	told   []core.RatingKey // that are kept for another episode
	other  core.Release     // what a search finds
	user   *core.User
	asked  []*core.Title     // what each open was asked for
	silent bool              // the app does not say how it plays
	names  map[string]string // of the versions, by the slot
}

func newVersionsWorld(t *testing.T, title *core.Title, other core.Release) *versionsWorld {
	t.Helper()
	db := store.OpenTest(t)
	lib, err := vault.Open(t.Context(), vault.Options{Dir: t.TempDir(), DB: db})
	if err != nil {
		t.Fatal(err)
	}
	return &versionsWorld{T: t, db: db, lib: lib, title: title, other: other, opens: map[string]string{}}
}

// still has the clock go on by itself while f waits, so that nothing slow takes any time. It
// is what it was before. What is stored is stored before that. Not on PostgreSQL: f reads
// the library, and a connection made under the test's clock cannot be closed after it.
func (w *versionsWorld) still(f func()) {
	w.Helper()
	if store.DialectOf(w.db) == store.Postgres {
		w.Skip("a connection made under the test's clock cannot be closed after it")
	}
	outside, now := w.T, time.Now()
	synctest.Test(outside, func(t *testing.T) {
		time.Sleep(time.Until(now))
		w.T = t
		defer func() { w.T = outside }()
		f()
	})
}

// Check is the sample of an NZB, whose one article is named after its version.
func (w *versionsWorld) Check(ctx context.Context, doc []byte) (bool, error) {
	for _, h := range w.copies {
		if h.Protocol != keep.UsenetProtocol || !strings.Contains(string(doc), h.Slot+"@x") {
			continue
		}
		w.opened = append(w.opened, h.Slot)
		if w.opens[h.Slot] == "slow" {
			<-ctx.Done()
			return false, ctx.Err()
		}
		return w.opens[h.Slot] != "fails", nil
	}
	return true, nil
}

// post stores an NZB of the copy, and has it be one.
func (w *versionsWorld) post(held *keep.Held) {
	w.Helper()
	doc := fmt.Sprintf(`<nzb><file subject="&quot;%s&quot; yEnc (1/1)" poster="A" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="500" number="1">%s@x</segment></segments></file></nzb>`, held.FilePath, held.Slot)
	key, err := w.lib.Put(w.Context(), vault.PutRequest{NZB: []byte(doc), Year: w.title.Year, Release: core.Release{ID: held.ReleaseID, GUID: held.ReleaseID, IndexerID: "ix", Name: held.ReleaseName, Size: held.FileSize, PubDate: time.Now().Add(-30 * 24 * time.Hour)}})
	if err == nil {
		err = w.lib.SetLayout(w.Context(), key, vault.Layout{Container: "raw", Members: []vault.Member{{Name: held.FilePath, Size: held.FileSize, Stored: true, Extents: []vault.Extent{{Size: held.FileSize}}}}})
	}
	rec, _, readErr := vault.ReadRecordFrame(w.Context(), w.lib, key)
	if err = errors.Join(err, readErr); err != nil {
		w.Fatal(err)
	}
	_, sum, ok := vault.FileSum(rec, held.FilePath)
	if !ok {
		w.Fatal("not described")
	}
	held.Protocol, held.VaultKey, held.InfoHash, held.PayloadCRC = keep.UsenetProtocol, string(key), string(key), sum
	held.Routes = []keep.HeldRoute{{ProviderID: keep.UsenetProvider, AccountFP: "a", CredentialFP: "set", ItemID: held.Slot, Status: keep.RoutePresent}}
}

// keptIn adds copies: "slot profile quality" with any of "pick", "fails", "slow",
// "off-account", "nzb", "no-codec" for a name that does not say it, and "as slot" for the file of that version.
func (w *versionsWorld) keptIn(copies ...string) {
	w.Helper()
	for i, copied := range copies {
		f := strings.Fields(copied)
		slot, profile, quality, more := f[0], f[1], f[2], f[3:]
		held := keep.Held{KeepID: int64(i + 1), First: 1, KeepRevision: 1, BindingRevision: 1, TitleKey: w.title.Key, Slot: slot, Profile: profile, Several: len(copies) > 1 || slot != keep.AutoSlot,
			HoldID: int64(i + 1), ReleaseID: "r-" + slot, Protocol: core.ProtocolTorrent, BoundBy: keep.BoundByAdd,
			Routes: []keep.HeldRoute{{ProviderID: "p", AccountFP: "a", CredentialFP: "set", ItemID: slot, Status: keep.RoutePresent}}}
		if at := slices.Index(more, "as"); at >= 0 {
			of := w.copies[slices.IndexFunc(w.copies, func(h keep.Held) bool { return h.Slot == more[at+1] })]
			held.InfoHash, held.VaultKey, held.PayloadCRC, held.FilePath, held.FileSize, held.ReleaseName = of.InfoHash, of.VaultKey, of.PayloadCRC, of.FilePath, of.FileSize, of.ReleaseName
		} else {
			held.InfoHash, held.FileSize = fmt.Sprintf("%040x", i+1), 12000<<20
			held.ReleaseName = "The.Signal.1999." + quality + ".x264-TOP"
			if slices.Contains(more, "no-codec") || strings.Contains(quality, "AV1") || strings.Contains(quality, "HEVC") {
				held.ReleaseName = "The.Signal.1999." + quality + "-TOP"
			}
			held.FilePath = held.ReleaseName + ".mkv"
			if slices.Contains(more, "nzb") {
				w.post(&held)
			} else {
				r := core.Release{ID: held.ReleaseID, GUID: held.ReleaseID, IndexerID: "ix", Name: held.ReleaseName, InfoHash: held.InfoHash, Protocol: core.ProtocolTorrent, Size: held.FileSize, PubDate: time.Now().Add(-30 * 24 * time.Hour)}
				put := vault.TorrentRecord(r, []vault.TorrentFile{{Path: held.FilePath, Size: held.FileSize}}, nil)
				put.Year = w.title.Year
				key, err := w.lib.Put(w.Context(), put)
				if err == nil {
					held.VaultKey = string(key)
					_, held.PayloadCRC, err = vault.ReadTorrentFrame(w.Context(), w.lib, key)
				}
				if err != nil {
					w.Fatal(err)
				}
			}
		}
		for _, m := range more {
			switch m {
			case "pick":
				held.BoundBy = keep.BoundByPick
			case "off-account":
				held.Routes = nil
			case "fails", "slow":
				w.opens[slot] = m
			}
		}
		w.copies = append(w.copies, held)
	}
}

// play is a play on a node that searches for something else, and says "slot, n searches".
func (w *versionsWorld) play(ctx context.Context, cfg config.Config, caps core.ClientCaps, prepare func(*Service)) (s *Service, got string) {
	w.Helper()
	cfg.Keep.Versions = []config.KeepVersion{{ID: config.KeepVersionHousehold}}
	w.names = map[string]string{}
	for i, c := range w.copies {
		if c.Slot != keep.AutoSlot && i%2 == 1 { // the settings do not have the others any more
			w.names[c.Slot] = "named " + c.Slot
			cfg.Keep.Versions = append(cfg.Keep.Versions, config.KeepVersion{ID: c.Slot, Name: "named " + c.Slot, Profile: c.Profile})
		}
	}
	s = w.service(cfg)
	if prepare != nil {
		prepare(s)
	}
	if _, asked := core.PlaybackSourceDecision(ctx); !asked && !w.silent {
		ctx = saysHow(ctx)
	}
	res, err := s.Resolve(core.WithExplicitPlay(ctx), core.ResolveRequest{Title: w.title, Client: caps, User: w.user})
	if err != nil {
		w.Fatal(err)
	}
	if got = "search"; res.KeptCopy {
		if p, err := debrid.DecodePayload(res.NZB); err == nil {
			got = p.TorrentID
		} else {
			got = w.copies[slices.IndexFunc(w.copies, func(h keep.Held) bool { return h.VaultKey == string(vault.KeyOf(res.Release)) })].Slot
		}
	}
	if version := s.Traces()[0].KeptVersion; res.KeptCopy {
		want := keptSelectionDetail
		if version != "" && version != keep.AutoSlot {
			name, known := w.names[version]
			if !known {
				name = w.copies[slices.IndexFunc(w.copies, func(h keep.Held) bool { return h.Slot == version })].Profile
			}
			want += ", version " + name
		}
		if res.SelectionDetail != want {
			w.Errorf("says %q, want %q", res.SelectionDetail, want)
		}
	}
	if n := w.inner.searches.Load(); n > 0 != (got == "search") {
		w.Errorf("%s with %d searches", got, n)
	}
	return s, got
}

// saysHow is a play of an app that says how it plays, as nearly all do.
func saysHow(ctx context.Context) context.Context {
	return core.WithSourceDecision(ctx, core.SourceDecision{Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}})
}

// service is a node that plays the copies.
func (w *versionsWorld) service(cfg config.Config) *Service {
	w.inner = &fakeIndexer{releases: []core.Release{w.other}}
	s := New(w.inner, w, nil, cfg, Options{Vault: w.lib,
		KeptCopies:      func(_ core.RatingKey, into []keep.Held) []keep.Held { return append(into, w.copies...) },
		KeptCredentials: func() map[string]string { return map[string]string{"p": "set", keep.UsenetProvider: "set"} },
		KeptRenumbered:  func(k core.RatingKey) { w.told = append(w.told, k) },
		KeptOpen: func(h keep.Held) func(string) {
			return func(reason string) {
				w.mu.Lock()
				defer w.mu.Unlock()
				w.notes = append(w.notes, fmt.Sprintf("%d:%s", h.KeepID, reason))
			}
		},
		FetchHeld: func(ctx context.Context, _ core.Release, item debrid.HeldItem) ([]byte, error) {
			w.opened, w.asked = append(w.opened, item.ItemID), append(w.asked, item.Title)
			switch w.opens[item.ItemID] {
			case "slow":
				<-ctx.Done()
				return nil, ctx.Err()
			case "fails":
				return nil, errors.New("not now")
			}
			return debrid.Payload{Provider: "p", Kind: "realdebrid", InfoHash: item.InfoHash, Path: item.Path, Size: item.Size, TorrentID: item.ItemID, Held: true}.Encode(), nil
		},
	})
	w.Cleanup(func() { _ = s.Close() })
	return s
}

// Which copy plays of a title that is kept in several versions, or in a further one alone.
// round is 1 for a version of the play's own profile and 2 for one of another profile.
func TestPlayOfVersions(t *testing.T) {
	const both4K, hd = "auto 4K 2160p.WEB-DL", "hd 1080p 1080p.WEB-DL"
	tv, phone, away, old := appleTVCaps(), phoneCaps(), appleTVCaps(), appleTVCaps()
	away.Remote = true
	old.VideoCodecs = []string{"h264", "hevc"}
	propers := func(p *core.QualityProfile) { p.CustomFormatScores = nil } // a Proper is before what a format scores
	only := func(c *config.Config) { c.Resolver.PreferDirectVersions = "only" }
	rule := func(action, source string, else_ ...string) func(*core.QualityProfile) {
		on := func(source string) []core.ReleaseCondition {
			return []core.ReleaseCondition{{Field: "source", Operator: "equals", Value: source}}
		}
		r := core.ReleaseRule{ID: "r", Name: "r", Action: action, Conditions: on(source)}
		if len(else_) > 0 {
			r.Fallback = on(else_[0])
		}
		return func(p *core.QualityProfile) { p.ReleaseRules = []core.ReleaseRule{r} }
	}
	blocked := func(id string) func(*versionsWorld, *Service) {
		return func(w *versionsWorld, s *Service) {
			if err := s.setTitleBlock(w.Context(), w.title, id, "", true, nil); err != nil {
				w.Fatal(err)
			}
			s.mu.Lock() // Play starts afresh in any case just after a block
			clear(s.searchCache)
			s.mu.Unlock()
		}
	}
	for _, tc := range []struct {
		name    string
		copies  []string
		caps    core.ClientCaps
		prepare func(*versionsWorld, *Service)
		profile func(*core.QualityProfile) // changes the 4K profile, the play's
		config  func(*config.Config)
		context func(context.Context, *versionsWorld) context.Context
		plays   string // "search" when none does
		round   int
		opened  string // each open, in order
		fell    string
	}{
		{name: "both are there, a television", copies: []string{both4K, hd}, caps: tv, plays: "auto", round: 1, opened: "auto"},
		{name: "both are there, away", copies: []string{both4K, hd}, caps: away, plays: "hd", round: 1, opened: "hd"},
		{name: "both are there, a phone", copies: []string{both4K, hd}, caps: phone, plays: "hd", round: 2, opened: "hd"},
		{name: "the 4K one is missing, a phone", copies: []string{hd}, caps: phone, plays: "hd", round: 2, opened: "hd"},
		{name: "the 4K one is missing, a television", copies: []string{hd}, caps: tv, plays: "search", fell: "cutoff"},
		{name: "a further one only, a television", copies: []string{"uhd 4K 2160p.WEB-DL"}, caps: tv, plays: "uhd", round: 1, opened: "uhd"},
		{name: "a further one only, away", copies: []string{"uhd 4K 2160p.WEB-DL"}, caps: away, plays: "search", fell: "rank"},
		{name: "it fails, a television", copies: []string{both4K + " fails", hd}, caps: tv, plays: "search", opened: "auto", fell: "open"},
		{name: "it fails, and there is another of the profile", copies: []string{both4K + " fails", "two 4K 2160p.BluRay", hd}, caps: tv, plays: "two", round: 1, opened: "auto two"},
		{name: "it fails, and another profile's is as good", copies: []string{both4K + " fails", "best Remux 2160p.BluRay", hd}, caps: tv, plays: "best", round: 2, opened: "auto best"},
		{name: "it is on no account, and another profile's is as good", copies: []string{both4K + " off-account", "best Remux 2160p.BluRay"}, caps: tv, plays: "best", round: 2, opened: "best"},
		{name: "it is blocked for the title", copies: []string{both4K, "best Remux 2160p.BluRay"}, caps: tv, prepare: blocked("r-auto"), plays: "best", round: 2, opened: "best"},
		{name: "all fail", copies: []string{both4K + " fails", "best Remux 2160p.BluRay fails", hd}, caps: tv, plays: "search", opened: "auto best", fell: "open"},
		{name: "the picked one first", copies: []string{both4K, "two 4K 2160p.WEB-DL pick"}, caps: tv, plays: "two", round: 1, opened: "two"},
		{name: "a pick of its own profile, below the best", copies: []string{"auto 4K 1080p.WEB-DL pick", hd}, caps: tv, plays: "auto", round: 1, opened: "auto"},
		{name: "a pick of another profile, below the best", copies: []string{both4K + " fails", "hd 1080p 1080p.WEB-DL pick"}, caps: tv, plays: "search", opened: "auto", fell: "open"},
		{name: "the best of the others", copies: []string{"auto 4K 2160p.WEB-DL off-account", "small SD 720p.WEB-DL", "web Web 1080p.WEBRip", "disc Disc 1080p.BluRay"}, caps: phone, plays: "disc", round: 2, opened: "disc"},
		{name: "the best of the others fails", copies: []string{"auto 4K 2160p.WEB-DL off-account", "small SD 720p.WEB-DL", "web Web 1080p.WEBRip", "disc Disc 1080p.BluRay fails"}, caps: phone, plays: "web", round: 2, opened: "disc web"},
		{name: "one file for both", copies: []string{both4K, "best Remux 2160p.WEB-DL as auto"}, caps: tv, plays: "auto", round: 1, opened: "auto"},
		{name: "one file for both, and it fails", copies: []string{both4K + " fails", "best Remux 2160p.WEB-DL as auto"}, caps: tv, plays: "search", opened: "auto", fell: "open"},
		{name: "one file for both, picked for one", copies: []string{"auto 4K 1080p.WEB-DL", "two 4K 1080p.WEB-DL as auto pick"}, caps: tv, plays: "two", round: 1, opened: "two"},
		{name: "a slow one has the time of all", copies: []string{both4K + " slow", "two 4K 2160p.WEB-DL", "best Remux 2160p.BluRay"}, caps: tv, plays: "search", opened: "auto", fell: "open"},
		{name: "another profile's in a language that the play's refuses", copies: []string{"hd 1080p 1080p.GERMAN.WEB-DL"}, caps: phone, profile: func(p *core.QualityProfile) {
			p.AudioLanguageMode, p.PreferredLanguages = core.AudioLanguageModeRequired, []string{"en"}
		}, plays: "search", fell: "gate"},
		{name: "another profile's of a release type that the play's refuses", copies: []string{"hd 1080p 1080p.WEB-DL"}, caps: phone, profile: func(p *core.QualityProfile) {
			p.QualityOrder, p.AllowedQualities = nil, []string{"bluray-2160", "bluray-1080"}
		}, plays: "search", fell: "gate"},
		{name: "another profile's of a size that the play's refuses", copies: []string{"hd 1080p 1080p.WEB-DL"}, caps: phone, profile: func(p *core.QualityProfile) { p.MaxSizeMBPerMin = 60 }, plays: "search", fell: "rank"},
		// What is there already is no listing of an indexer, for any play (sourceRule.takes).
		{name: "another profile's torrent, the play's searches Usenet alone", copies: []string{"hd 1080p 1080p.WEB-DL"}, caps: phone, profile: func(p *core.QualityProfile) {
			p.Sources = &core.ReleaseSources{From: core.SourcesUsenet}
		}, plays: "hd", round: 2, opened: "hd"},
		{name: "a television without AV1", copies: []string{"auto 4K 2160p.WEB-DL off-account", "proper Remux 2160p.WEB-DL.PROPER.AV1", "plain Disc 2160p.WEB-DL.HEVC"}, caps: old, config: only, profile: propers, plays: "plain", round: 2, opened: "plain"},
		{name: "that one fails, and the other has to be converted", copies: []string{"auto 4K 2160p.WEB-DL off-account", "proper Remux 2160p.WEB-DL.PROPER.AV1", "plain Disc 2160p.WEB-DL.HEVC fails"}, caps: old, config: only, profile: propers, plays: "search", opened: "plain", fell: "account"},
		{name: "a television that has AV1", copies: []string{"auto 4K 2160p.WEB-DL off-account", "proper Remux 2160p.WEB-DL.PROPER.AV1", "plain Disc 2160p.WEB-DL.HEVC"}, caps: tv, config: only, profile: propers, plays: "proper", round: 2, opened: "proper"},
		{name: "one that has to be converted, and one that is not of the best", copies: []string{"proper Remux 2160p.WEB-DL.AV1", "plain Disc 1080p.WEB-DL.HEVC"}, caps: old, plays: "search", fell: "cutoff"},
		{name: "an NZB of the play's profile", copies: []string{both4K + " nzb", hd}, caps: tv, plays: "auto", round: 1, opened: "auto"},
		{name: "an NZB of another profile", copies: []string{both4K, hd + " nzb"}, caps: phone, plays: "hd", round: 2, opened: "hd"},
		{name: "the best of the others is a broken NZB", copies: []string{both4K + " off-account", "web Web 1080p.WEBRip nzb", "disc Disc 1080p.BluRay nzb fails"}, caps: phone, plays: "web", round: 2, opened: "disc web"},
		{name: "a slow torrent leaves an NZB the rest of its time", copies: []string{both4K + " slow", "two 4K 2160p.WEB-DL nzb"}, caps: tv, plays: "two", round: 1, opened: "auto two"},
		{name: "a slow NZB leaves a torrent none", copies: []string{both4K + " nzb slow", "two 4K 2160p.WEB-DL"}, caps: tv, plays: "search", opened: "auto", fell: "open"},
		{name: "a prepared copy is playing", copies: []string{both4K, hd}, caps: phone, context: func(ctx context.Context, w *versionsWorld) context.Context {
			return context.WithValue(ctx, preparedAutoKey{}, &core.Resolution{Title: w.title.Key, Release: keptOther(), NZB: []byte("nzb:other")})
		}, plays: "search", fell: "playing"},
		{name: "a rule of the play's profile rejects the best one", copies: []string{both4K + " off-account", "web Web 1080p.WEBRip", "disc Disc 1080p.BluRay"}, caps: phone, profile: rule("avoid", "bluray"), plays: "web", round: 2, opened: "web"},
		{name: "a rule has the best one be a last resort", copies: []string{both4K + " off-account", "web Web 1080p.WEBRip", "disc Disc 1080p.BluRay"}, caps: phone, profile: rule("require", "webrip", "bluray"), plays: "web", round: 2, opened: "web"},
		{name: "one version, a phone", copies: []string{"auto 1080p 1080p.WEB-DL"}, caps: phone, plays: "search", fell: "profile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersionsWorld(t, matrixTitle(), keptOther())
			w.title.HomeVideoReleased = w.title.Released.AddDate(0, 6, 0)
			w.keptIn(tc.copies...)
			cfg := testCfg()
			cfg.Quality.Default, cfg.Quality.DefaultAway = "4K", "1080p"
			cfg.Quality.Rules = nil
			for i := range cfg.Quality.Profiles {
				if p := &cfg.Quality.Profiles[i]; p.Name == "4K" && tc.profile != nil {
					tc.profile(p)
				}
			}
			if tc.config != nil {
				tc.config(&cfg)
			}
			var prepare func(*Service)
			if tc.prepare != nil {
				prepare = func(s *Service) { tc.prepare(w, s) }
			}
			var s *Service
			var got string
			play := func() {
				ctx := w.Context()
				if tc.context != nil {
					ctx = tc.context(ctx, w)
				}
				s, got = w.play(ctx, cfg, tc.caps, prepare)
			}
			if strings.Contains(strings.Join(tc.copies, " "), "slow") {
				w.still(play)
			} else {
				play()
			}
			if got != tc.plays || strings.Join(w.opened, " ") != tc.opened {
				t.Errorf("%s plays after %q, want %s after %q; %v", got, w.opened, tc.plays, tc.opened, s.KeptPlayStatus())
			}
			trace := s.Traces()[0]
			status := s.KeptPlayStatus()
			if tc.round == 0 {
				if trace.KeptVersion != "" || status["fellThrough"].(map[string]int64)[tc.fell] != 1 {
					t.Errorf("the version %q, %v", trace.KeptVersion, status)
				}
				return
			}
			held := w.copies[slices.IndexFunc(w.copies, func(h keep.Held) bool { return h.Slot == tc.plays })]
			if trace.KeptVersion != tc.plays || (held.Profile == trace.Profile) != (tc.round == 1) {
				t.Errorf("the trace has the version %q for the profile %s, the copy is %s's", trace.KeptVersion, trace.Profile, held.Profile)
			}
			if want := fmt.Sprintf("%d:", held.KeepID); held.Protocol == core.ProtocolTorrent && (len(w.notes) == 0 || w.notes[len(w.notes)-1] != want) {
				t.Errorf("told of %q, want %q", w.notes, want)
			}
		})
	}
}

// A copy of another profile's version plays without a search only when it is beyond doubt.
// In every other case a search decides, with the copy among its results.
func TestSureOfAnotherVersion(t *testing.T) {
	// The film has 12 GB in 136 minutes, some 14 Mbit/s with its peaks.
	type choice struct {
		name string
		sure bool
	}
	for _, device := range []choice{{"plays it", true}, {"converts it", false}, {"may play it", false}, {"does not say what it plays", false}, {"always has it converted", false}, {"does not say how it plays", false}} {
		for _, quality := range []choice{{"2160p", true}, {"1080p", false}} {
			for _, wish := range []choice{{"none", true}, {"a height", false}, {"an output box", false}} {
				for _, limit := range []choice{{"none", true}, {"one that it is far below", true}, {"the client's", false}, {"the server's for plays away", false}, {"the request's", false}, {"the upload budget's", false}, {"one with no room for its peaks", false}} {
					doubts := 0
					for _, c := range []choice{device, quality, wish, limit} {
						if !c.sure {
							doubts++
						}
					}
					if doubts > 2 {
						continue
					}
					t.Run(strings.Join([]string{device.name, quality.name, wish.name, limit.name}, "/"), func(t *testing.T) {
						t.Parallel()
						w := newVersionsWorld(t, matrixTitle(), keptOther())
						cfg := testCfg()
						cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "4K", "4K", nil
						caps, copied := appleTVCaps(), "disc Disc "+quality.name+".BluRay"
						caps.VideoCodecs = []string{"h264", "hevc"}
						switch device.name {
						case "converts it":
							copied += ".AV1"
						case "may play it":
							copied += " no-codec"
						case "does not say what it plays":
							caps.Product, caps.VideoCodecs = "", nil
						case "always has it converted":
							caps.AlwaysEncodeVideo, caps.Containers = true, []string{"mp4"}
						case "does not say how it plays":
							w.silent = true
						}
						options := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
						switch wish.name {
						case "a height":
							caps.PreferredSourceHeight = 1080
						case "an output box":
							options.AllowStreamSizeLimit, options.MaxWidth, options.MaxHeight = true, 3840, 2160
						}
						switch limit.name {
						case "one that it is far below":
							caps.Remote, caps.MaxBitrateKbps, cfg.Transcode.RemoteMaxBitrateKbps = true, 120000, 100000
						case "the client's":
							caps.MaxBitrateKbps = 8000
						case "the server's for plays away":
							caps.Remote, cfg.Transcode.RemoteMaxBitrateKbps = true, 8000
						case "the request's":
							options.MaxBitrateKbps = 8000
						case "the upload budget's":
							caps.UploadBudgetCapKbps = 8000
						case "one with no room for its peaks":
							options.MaxBitrateKbps = 13000
						}
						w.keptIn(copied)
						ctx := t.Context()
						if !w.silent {
							ctx = core.WithSourceDecision(ctx, core.SourceDecision{Options: options})
						}
						want := "search"
						if device.sure && quality.sure && wish.sure && limit.sure {
							want = "disc"
						}
						if s, got := w.play(ctx, cfg, caps, nil); got != want || len(w.opened) > 0 != (want == "disc") {
							t.Errorf("%s plays after %q, want %s; %v", got, w.opened, want, s.KeptPlayStatus())
						}
					})
				}
			}
		}
	}
}

// The doubts that the table above does not have, each beside a play without it.
func TestSureOfAFile(t *testing.T) {
	const film = "disc Disc 2160p.BluRay.HEVC"
	measured := core.MediaInfo{Container: "mkv", Duration: 136 * time.Minute, Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 3840, Height: 2160}, {Index: 1, Type: "audio", Codec: "ac3", Channels: 6}}}
	// The ranking looks at no device then.
	anyVersion := func(c *config.Config) { c.Resolver.PreferDirectVersions = "off" }
	prefers := func(language string) func(*config.Config) {
		return func(c *config.Config) {
			for i := range c.Quality.Profiles {
				c.Quality.Profiles[i].AudioLanguageMode, c.Quality.Profiles[i].PreferredLanguages = core.AudioLanguageModePreferred, []string{language}
			}
		}
	}
	decides := func(copied bool) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			d, _ := core.PlaybackSourceDecision(saysHow(ctx))
			d.Decide = func(core.MediaInfo, *core.Resolution) core.Decision {
				return core.Decision{Kind: core.DecisionTranscode, VideoCopy: copied}
			}
			return core.WithSourceDecision(ctx, d)
		}
	}
	for _, tc := range []struct {
		name    string
		caps    func(*core.ClientCaps)
		config  func(*config.Config)
		probed  bool
		context func(context.Context) context.Context
		audio   string // what was measured
		slow    bool
		plays   bool
	}{
		{name: "nothing in the way", plays: true},
		{name: "measured, and its picture is copied", probed: true, context: decides(true), plays: true},
		{name: "measured, and its picture is converted", probed: true, context: decides(false)},
		{name: "the app wants no look at the device", caps: func(c *core.ClientCaps) { c.NoDeviceFit = true }},
		{name: "a screen of that height", caps: func(c *core.ClientCaps) { c.DeviceMaxHeight, c.DeviceMaxHeightCaptured = 2160, true }, config: anyVersion, plays: true},
		{name: "a lower screen", caps: func(c *core.ClientCaps) { c.DeviceMaxHeight, c.DeviceMaxHeightCaptured = 1080, true }, config: anyVersion},
		{name: "a rule with room", config: func(c *config.Config) {
			c.Quality.Rules = []config.QualityRule{{Name: "all", MaxBitrateKbps: 14000}}
		}, plays: true},
		{name: "a rule without room for its peaks", config: func(c *config.Config) {
			c.Quality.Rules = []config.QualityRule{{Name: "all", MaxBitrateKbps: 13000}}
		}},
		{name: "the client's with room", caps: func(c *core.ClientCaps) { c.MaxBitrateKbps = 14000 }, plays: true},
		{name: "the client's without room for its peaks", caps: func(c *core.ClientCaps) { c.MaxBitrateKbps = 13000 }},
		{name: "the server's with room", caps: func(c *core.ClientCaps) { c.Remote = true }, config: func(c *config.Config) { c.Transcode.RemoteMaxBitrateKbps = 14000 }, plays: true},
		{name: "the server's without room for its peaks", caps: func(c *core.ClientCaps) { c.Remote = true }, config: func(c *config.Config) { c.Transcode.RemoteMaxBitrateKbps = 13000 }},
		{name: "the server's, at home", config: func(c *config.Config) { c.Transcode.RemoteMaxBitrateKbps = 13000 }, plays: true},
		{name: "the upload budget's with room", caps: func(c *core.ClientCaps) { c.UploadBudgetCapKbps = 14000 }, plays: true},
		{name: "the upload budget's without room for its peaks", caps: func(c *core.ClientCaps) { c.UploadBudgetCapKbps = 13000 }},
		{name: "in the language that is preferred", audio: "en", config: prefers("en"), plays: true},
		{name: "in the title's own, and another is preferred", audio: "en", config: prefers("fr")},
		{name: "it was slow before", slow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := matrixTitle()
			if tc.audio != "" {
				title.Language = "en"
			}
			w := newVersionsWorld(t, title, keptOther())
			w.keptIn(film)
			cfg := testCfg()
			cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "4K", "4K", nil
			if tc.config != nil {
				tc.config(&cfg)
			}
			caps, ctx := appleTVCaps(), t.Context()
			if tc.caps != nil {
				tc.caps(&caps)
			}
			if tc.context != nil {
				ctx = tc.context(ctx)
			}
			want := "search"
			if tc.plays {
				want = "disc"
			}
			if s, got := w.play(ctx, cfg, caps, func(s *Service) {
				is := measured
				if tc.audio != "" {
					is.Streams = slices.Clone(is.Streams)
					is.Streams[1].Language = tc.audio
				}
				s.SetProbedMedia(func(core.Release) (core.MediaInfo, bool) { return is, tc.probed || tc.audio != "" })
				if tc.slow {
					s.rememberSlowPlayback(playbackSourceKey{w.title.Key, slowPlaybackPath{"vault-" + w.copies[0].VaultKey, "debrid-unknown"}}, time.Now())
				}
			}); got != want {
				t.Errorf("%s plays, want %s; %v", got, want, s.KeptPlayStatus())
			}
		})
	}
}

// Of a season pack the size of the one file counts: 2 GB in 49 minutes, 5.7 Mbit/s and 6.3
// with its peaks.
func TestSureOfAFileInAPack(t *testing.T) {
	setup := packSetup()
	for _, tc := range []struct {
		server, client int
		want           string
	}{{8000, 0, "hd"}, {6000, 0, "search"}, {0, 8000, "hd"}, {0, 6000, "search"}} {
		w := newVersionsWorld(t, setup.title, rel("other", "Boundary.Bay.S01E03.720p.WEB-DL.H.264-OTHER", 900))
		put := vault.TorrentRecord(core.Release{ID: "pack", GUID: "pack", IndexerID: "ix", Name: setup.name, InfoHash: hashOfPack, Protocol: core.ProtocolTorrent, Size: 8000 << 20, PubDate: time.Now().Add(-30 * 24 * time.Hour)}, setup.files, nil)
		put.Season, put.Year = 1, setup.title.Year
		key, err := w.lib.Put(t.Context(), put)
		if err != nil {
			t.Fatal(err)
		}
		_, crc, err := vault.ReadTorrentFrame(t.Context(), w.lib, key)
		if err != nil {
			t.Fatal(err)
		}
		w.copies = []keep.Held{{KeepID: 1, First: 1, KeepRevision: 1, BindingRevision: 1, TitleKey: setup.title.Key, Slot: "hd", Profile: "Another", Several: true, HoldID: 1, ReleaseID: "pack", ReleaseName: setup.name, Protocol: core.ProtocolTorrent, InfoHash: hashOfPack, VaultKey: string(key), PayloadCRC: crc,
			FilePath: setup.path, FileSize: setup.size, BoundBy: keep.BoundByAdd, Routes: []keep.HeldRoute{{ProviderID: "p", AccountFP: "a", CredentialFP: "set", ItemID: "hd", Status: keep.RoutePresent}}}}
		cfg := testCfg()
		cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules, cfg.Transcode.RemoteMaxBitrateKbps = "1080p", "1080p", nil, tc.server
		caps := webCaps()
		caps.Remote, caps.MaxBitrateKbps = true, tc.client
		if s, got := w.play(t.Context(), cfg, caps, nil); got != tc.want {
			t.Errorf("%+v: %s plays; %v", tc, got, s.KeptPlayStatus())
		}
	}
}

const hashOfPack = "00000000000000000000000000000000000000aa"

// After a doubt the search has the copy that is there among its results, beside what an
// indexer finds, and takes it when it is the better one.
func TestSearchHasTheOtherVersion(t *testing.T) {
	for _, tc := range []struct{ name, copied, found, wins string }{
		{"it is better", "disc Disc 2160p.BluRay.AV1", "The.Signal.1999.1080p.BluRay.x264-OTHER", "disc"},
		{"the found one is better", "disc Disc 1080p.BluRay", "The.Signal.1999.2160p.BluRay.HEVC-OTHER", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersionsWorld(t, matrixTitle(), rel("other", tc.found, 12000))
			w.keptIn(tc.copied)
			cfg := testCfg()
			cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = "4K", "4K", nil
			caps := appleTVCaps()
			caps.VideoCodecs = []string{"h264", "hevc"}
			s := w.service(cfg)
			res, err := s.Resolve(core.WithExplicitPlay(saysHow(t.Context())), core.ResolveRequest{Title: w.title, Client: caps})
			if err != nil {
				t.Fatal(err)
			}
			wins, rows := "other", 0
			if res.Release.InfoHash == w.copies[0].InfoHash {
				wins = "disc"
			}
			found := append([]core.Release{res.Release}, res.Alternates...)
			for _, r := range found {
				if r.InfoHash == w.copies[0].InfoHash {
					rows++
				}
			}
			if wins != tc.wins || res.KeptCopy || rows != 1 || w.inner.searches.Load() == 0 {
				t.Errorf("%s wins (kept %t) after %d searches, and the copy is %d times among %+v", wins, res.KeptCopy, w.inner.searches.Load(), rows, found)
			}
		})
	}
}

// The best quality that a play can have is that of its profile within the height that the
// play is held to, whatever holds it there.
func TestBestWithinHeight(t *testing.T) {
	groups := func(names ...string) (order []core.QualityItem) {
		for _, n := range names {
			order = append(order, core.QualityItem{Name: n, Qualities: strings.Split(n, ",")})
		}
		return order
	}
	resolutions := config.ResolutionGroups(2160, 720)
	remux := groups("remux-2160", "webdl-2160", "remux-1080", "bluray-1080,webdl-1080", "webdl-720")
	tv, phone, away, ruled := appleTVCaps(), phoneCaps(), appleTVCaps(), appleTVCaps()
	away.Remote, away.MaxBitrateKbps = true, 4000
	for _, tc := range []struct {
		name   string
		order  []core.QualityItem
		height int // the profile's own limit
		caps   core.ClientCaps
		rule   int // what a rule of the household limits plays to
		size   int64
		best   []string // of these is the copy; none is below
		below  []string
	}{
		{name: "no order, a 4K television", height: 2160, caps: tv, best: []string{"2160p.WEB-DL"}, below: []string{"1080p.WEB-DL", "1080p.BluRay.REMUX"}},
		{name: "no order, a phone", height: 2160, caps: phone, best: []string{"1080p.WEB-DL"}, below: []string{"720p.WEB-DL"}},
		{name: "no order and no limit, a 4K television", caps: tv, below: []string{"2160p.WEB-DL", "1080p.WEB-DL"}},
		{name: "no order and no limit, a phone", caps: phone, best: []string{"1080p.WEB-DL"}, below: []string{"720p.WEB-DL"}},
		{name: "resolutions, a 4K television", order: resolutions, height: 2160, caps: tv, best: []string{"2160p.WEB-DL", "2160p.BluRay"}, below: []string{"1080p.BluRay.REMUX", "720p.WEB-DL"}},
		{name: "resolutions, a phone", order: resolutions, height: 2160, caps: phone, best: []string{"1080p.WEB-DL", "1080p.BluRay"}, below: []string{"720p.WEB-DL"}},
		{name: "resolutions, a rule for 1080p", order: resolutions, height: 2160, caps: ruled, rule: 1080, best: []string{"1080p.WEB-DL"}, below: []string{"720p.WEB-DL"}},
		{name: "remuxes first, a 4K television", order: remux, height: 2160, caps: tv, best: []string{"2160p.BluRay.REMUX"}, below: []string{"2160p.WEB-DL", "1080p.BluRay.REMUX"}},
		{name: "remuxes first, a phone", order: remux, height: 2160, caps: phone, best: []string{"1080p.BluRay.REMUX"}, below: []string{"1080p.WEB-DL", "1080p.BluRay"}},
		{name: "nothing of the order within the height", order: groups("remux-2160", "webdl-2160"), height: 2160, caps: phone, below: []string{"1080p.WEB-DL"}},
		{name: "a quality that nobody knows, by an order", order: resolutions, height: 2160, caps: phone, below: []string{"DVDSCR.Rip", "Extended"}},
		{name: "a quality that nobody knows, without one", height: 2160, caps: phone, below: []string{"Extended"}},
		{name: "away with 4 Mbit/s, a file that fits", order: resolutions, height: 1080, caps: away, size: 2500 << 20, best: []string{"1080p.WEB-DL"}, below: []string{"720p.WEB-DL"}},
	} {
		cfg := testCfg()
		p, _ := core.FindProfile(cfg.Quality.Profiles, "4K")
		p.QualityOrder, p.MaxHeight, p.MinHeight, p.AllowedQualities = tc.order, tc.height, 0, nil
		p.MinSizeMBPerMin, p.MaxSizeMBPerMin = 0, 0
		cfg.Quality.Profiles, cfg.Quality.Default, cfg.Quality.DefaultAway, cfg.Quality.Rules = []core.QualityProfile{p}, "4K", "4K", nil
		if tc.rule != 0 {
			cfg.Quality.Rules = []config.QualityRule{{ID: "r", MaxHeight: tc.rule}}
		}
		s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
		profile := SelectProfile(s.qualityCfg(), tc.caps, nil)
		for want, names := range map[bool][]string{true: tc.best, false: tc.below} {
			for _, name := range names {
				var trace Trace
				size := tc.size
				if size == 0 {
					size = 12000 << 20
				}
				if strings.Contains(name, "REMUX") {
					size = 40000 << 20
				}
				title := matrixTitle()
				r := core.Release{ID: "r", Name: "The.Signal.1999." + name + ".x264-TOP", InfoHash: hashTop, Protocol: core.ProtocolTorrent, Size: size}
				search := searchRequestFor(title)
				ranked, _, err := s.rankCandidatesLocal(t.Context(), core.ResolveRequest{Title: title, Client: tc.caps}, search, profile, s.normalizeSearchResults(search, []core.Release{r}), &trace, "", false)
				if err != nil {
					t.Fatal(err)
				}
				if got := len(ranked) == 1 && bestWithinHeight(ranked[0], profile); got != want {
					t.Errorf("%s: %s is the best: %t; %+v", tc.name, name, got, trace.Candidates)
				}
			}
		}
		_ = s.Close()
	}
}

// A title in one version has its copy for the profile it is kept with and for no other,
// whatever kind of play it is: as without Keep, and nothing is opened.
func TestOneVersionParity(t *testing.T) {
	for _, row := range keptRows() {
		t.Run(row.name, func(t *testing.T) {
			setup := filmSetup()
			if row.setup != nil {
				row.setup(&setup)
			}
			setup.second = false
			play := func(kept bool, profile string) (got string, s *Service, w *keptWorld) {
				w = newKeptWorld(t, setup)
				var record *keep.Held
				if held := w.held; kept {
					if row.record != nil && !strings.Contains(row.name, "account") {
						row.record(&held)
					}
					held.Profile = profile
					record = &held
				}
				inner := core.Indexer(&fakeIndexer{releases: []core.Release{keptOther()}})
				if row.inner != nil {
					inner = row.inner(inner)
				}
				s = w.resolver(record, inner)
				if row.node != nil && !strings.Contains(row.name, "account") {
					row.node(w)
				}
				if row.play != nil {
					row.play(s, w)
				}
				ctx := w.ctx
				if row.ctx != nil {
					ctx = row.ctx(ctx, w)
				}
				req := core.ResolveRequest{Title: w.title, Client: webCaps()}
				if row.caps.Product != "" {
					req.Client = row.caps
				}
				if row.req != nil {
					row.req(&req)
				}
				res, err := s.Resolve(core.WithExplicitPlay(saysHow(ctx)), req)
				if traces := s.Traces(); len(traces) > 0 && traces[0].KeptVersion != "" {
					t.Errorf("the trace names the version %q", traces[0].KeptVersion)
				}
				return keptSignature(s, res, err), s, w
			}
			got, s, w := play(true, "Another")
			if want, _, _ := play(false, ""); got != want {
				t.Errorf("not the ordinary play:\n kept    %s\n without %s", got, want)
			}
			if status := s.KeptPlayStatus(); w.opens.Load() != 0 || status["served"] != int64(0) {
				t.Errorf("%d opens, %v", w.opens.Load(), status)
			}
		})
	}
}

// Versions of an episode have their copies in season packs, one for both or each its own,
// and each copy is asked for under the number that it was chosen by.
func TestPlayOfVersionsInPacks(t *testing.T) {
	setup := packSetup()
	story := func(episode int) keep.Story {
		return keep.Story{By: core.MetadataTMDB, ID: 7, Season: 1, Episode: episode}
	}
	for _, tc := range []struct {
		name   string
		shared bool
		fails  string
		plays  string
		opened string
		asked  []int // the episode of each open
		first  int64 // the episode that the first version was bound for
		choice bool  // the viewer has 720p for the series
	}{
		{"one pack", true, "", "auto", "auto", []int{3}, 7, false},
		{"one pack, and it fails", true, "auto", "search", "auto", []int{3}, 7, false},
		{"a pack each, and the first fails", false, "auto", "two", "auto two", []int{3, 4}, 7, false},
		{"the first is for another episode", false, "", "two", "two", []int{4}, 8, false},
		{"one file, bound to the first for another episode", true, "", "two", "two", []int{3}, 8, false},
		{"the series is watched in 720p", false, "", "search", "", nil, 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := episodeTitle()
			title.IDs.TMDB, title.Episode = 7, 4 // it was the third when the first copy was chosen
			w := newVersionsWorld(t, title, rel("other", "Boundary.Bay.S01E04.1080p.BluRay.x264-OTHER", 3000))
			for i, slot := range []string{keep.AutoSlot, "two"} {
				hash, file, of := fmt.Sprintf("%040x", 1), setup.files[2], story(3)
				if i == 1 && !tc.shared {
					hash, file, of = fmt.Sprintf("%040x", 2), setup.files[3], story(4)
				}
				if i == 0 {
					of.ID = tc.first
				}
				r := core.Release{ID: "r-" + slot, GUID: "r-" + slot, IndexerID: "ix", Name: setup.name, InfoHash: hash, Protocol: core.ProtocolTorrent, Size: 8000 << 20, PubDate: time.Now().Add(-30 * 24 * time.Hour)}
				put := vault.TorrentRecord(r, setup.files, nil)
				put.Season, put.Year = 1, title.Year
				key, err := w.lib.Put(t.Context(), put)
				if err != nil {
					t.Fatal(err)
				}
				_, crc, err := vault.ReadTorrentFrame(t.Context(), w.lib, key)
				if err != nil {
					t.Fatal(err)
				}
				w.copies = append(w.copies, keep.Held{KeepID: int64(i + 1), First: 1, KeepRevision: 1, BindingRevision: 1, TitleKey: title.Key, Slot: slot, Profile: "1080p", Several: true, HoldID: int64(i + 1),
					ReleaseID: r.ID, ReleaseName: r.Name, Protocol: core.ProtocolTorrent, InfoHash: hash, VaultKey: string(key), PayloadCRC: crc, FilePath: file.Path, FileSize: file.Size, BoundBy: keep.BoundByAdd, Story: of,
					Routes: []keep.HeldRoute{{ProviderID: "p", AccountFP: "a", CredentialFP: "set", ItemID: slot, Status: keep.RoutePresent}}})
			}
			if tc.fails != "" {
				w.opens[tc.fails] = "fails"
			}
			var prepare func(*Service)
			if title.ShowKey = core.ShowKey(1396); tc.choice {
				w.user = &core.User{ID: 7}
				prepare = func(s *Service) {
					watched := *title
					watched.Key, watched.Episode = core.EpisodeKey(1396, 1, 1), 1
					if err := s.RecordViewerChoice(t.Context(), 7, &watched, "ep1", rel("ep1", "Boundary.Bay.S01E01.720p.WEB-DL.H.264-ELSE", 900), nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			s, got := w.play(t.Context(), testCfg(), webCaps(), prepare)
			var asked []int
			for _, a := range w.asked {
				asked = append(asked, a.Episode)
			}
			if got != tc.plays || strings.Join(w.opened, " ") != tc.opened || !slices.Equal(asked, tc.asked) {
				t.Errorf("%s plays after %q for episodes %v, want %s after %q for %v; %v", got, w.opened, asked, tc.plays, tc.opened, tc.asked, s.KeptPlayStatus())
			}
			if (len(w.told) == 1) != (tc.first != 7) {
				t.Errorf("tells of %v", w.told)
			}
			if tc.choice && s.KeptPlayStatus()["fellThrough"].(map[string]int64)["show-choice"] != 1 {
				t.Errorf("%v", s.KeptPlayStatus())
			}
		})
	}
}

// The time of an open is that of the asking alone: a copy that came in it is checked in the
// time of the play. That the viewer has left by then, or that the play ran out of time, says
// nothing of the copy, and Keep is told nothing.
func TestKeptOpenChecksAfterItsTime(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second func(context.Context, context.CancelFunc) error // the check before the open, and after it
		plays         bool
		failed        string
		notes         string
	}{
		{name: "in time", plays: true, notes: "1:"},
		{name: "another title's", second: func(context.Context, context.CancelFunc) error { return errors.New("another title") }, failed: "identity", notes: "1:identity"},
		{name: "the viewer left", second: func(_ context.Context, leave context.CancelFunc) error { leave(); return errors.New("another title") }, failed: "time"},
		{name: "the viewer left before the open", first: func(_ context.Context, leave context.CancelFunc) error { leave(); return errors.New("another title") }, failed: "time"},
		{name: "out of time", second: func(context.Context, context.CancelFunc) error {
			return fmt.Errorf("names: %w", context.DeadlineExceeded)
		}, failed: "time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newVersionsWorld(t, matrixTitle(), keptOther())
			w.keptIn("auto 1080p 1080p.WEB-DL")
			s := w.service(testCfg())
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			ctx = core.WithPlaybackIdentityCheck(ctx, func(ctx context.Context, _ *core.Title, _ core.Release, payload []byte) error {
				if check := map[bool]func(context.Context, context.CancelFunc) error{true: tc.first, false: tc.second}[payload == nil]; check != nil {
					return check(ctx, leave)
				}
				if at, ok := ctx.Deadline(); ok {
					t.Errorf("checked until %s", at)
				}
				return nil
			})
			held := w.copies[0]
			rel, ok := s.keptRelease(ctx, s.searchRequest(ctx, w.title), held)
			if !ok {
				t.Fatal("no release")
			}
			ctx = context.WithValue(ctx, observationTitleKey{}, w.title)
			_, ok = s.openKept(ctx, time.Now().Add(time.Hour), core.ResolveRequest{Title: w.title}, rel, held, held.Routes)
			failed := s.KeptPlayStatus()["openFailed"].(map[string]int64)
			if ok != tc.plays || tc.failed != "" && failed[tc.failed] != 1 || strings.Join(w.notes, " ") != tc.notes {
				t.Errorf("opens %t, told of %q, %v", ok, w.notes, failed)
			}
		})
	}
}

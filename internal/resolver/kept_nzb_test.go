package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

const keptPost = `<nzb><file subject="&quot;The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-TOP.mkv&quot; yEnc (1/1)" poster="A" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="500" number="1">one@x</segment></segments></file>%</nzb>`

// keptPosting has w keep its title from an NZB instead of a torrent. extra is a second
// film in the posting.
func (w *keptWorld) keptPosting(extra bool) keep.Held {
	w.t.Helper()
	more, layout := "", vault.Layout{Container: "raw", Members: []vault.Member{{Name: keptFilmPath, Size: keptFilmSize, Stored: true, Extents: []vault.Extent{{Size: keptFilmSize}}}}}
	if extra {
		more = `<file subject="&quot;The.Signal.1999.Extended.1080p.mkv&quot; yEnc (1/1)" poster="A" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="900" number="1">two@x</segment></segments></file>`
		layout.Members = append(layout.Members, vault.Member{Name: "The.Signal.1999.Extended.1080p.mkv", Size: 2 * keptFilmSize, Stored: true, Extents: []vault.Extent{{File: 1, Size: 2 * keptFilmSize}}})
	}
	r := core.Release{ID: "post", GUID: "post", IndexerID: "ix", Indexer: "fake", Name: keptFilmName, Size: keptFilmSize, PubDate: time.Now().Add(-30 * 24 * time.Hour), Grabs: 10}
	key, err := w.lib.Put(w.ctx, vault.PutRequest{NZB: []byte(strings.Replace(keptPost, "%", more, 1)), Release: r, Year: 1999})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.lib.SetLayout(w.ctx, key, layout); err != nil {
		w.t.Fatal(err)
	}
	rec, _, err := vault.ReadRecordFrame(w.ctx, w.lib, key)
	if err != nil {
		w.t.Fatal(err)
	}
	_, sum, ok := vault.FileSum(rec, keptFilmPath)
	if !ok {
		w.t.Fatal("not described")
	}
	held := w.held
	held.Protocol, held.VaultKey, held.InfoHash, held.PayloadCRC = keep.UsenetProtocol, string(key), string(key), sum
	held.Routes = []keep.HeldRoute{{ProviderID: keep.UsenetProvider, AccountFP: "old", CredentialFP: "set", ItemID: "member", Status: keep.RoutePresent}}
	return held
}

// A kept NZB plays from what is stored, without a search or a download, and is the
// file Keep is bound to. When an article is missing Keep is told of the file, and the
// play goes its ordinary way.
func TestKeptNZBPlays(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pack   bool
		dead   bool
		gone   bool
		change func(w *keptWorld, h *keep.Held)
		fell   string
		answer error  // of the check, which else goes by gone
		leaves bool   // the viewer, while it is checked
		notes  string // of the open: "" that it opened, "-" for none
	}{
		{name: "alone in its posting"},
		{name: "beside a bigger one", pack: true},
		{name: "in a posting marked as dead", dead: true},
		{name: "an article is missing", gone: true, fell: "open", notes: "gone"},
		{name: "the providers do not answer", answer: core.ErrSourceUnavailable, fell: "open", notes: "-"},
		{name: "an article is broken", answer: core.ErrArticleCorrupt, fell: "open", notes: "unusable"},
		{name: "the file is something else", answer: core.ErrNotMediaFile, fell: "open", notes: "unusable"},
		{name: "out of time", answer: context.DeadlineExceeded, fell: "open", notes: "-"},
		{name: "the viewer leaves", leaves: true, answer: context.Canceled, fell: "open", notes: "-"},
		{name: "the file is another now", fell: "proof", notes: "-", change: func(w *keptWorld, h *keep.Held) { h.PayloadCRC++ }},
		{name: "without Usenet providers", fell: "account", notes: "-", change: func(w *keptWorld, h *keep.Held) { h.Routes[0].CredentialFP = "none" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newKeptWorld(t, filmSetup())
			held := w.keptPosting(tc.pack)
			if tc.dead {
				if err := w.lib.MarkHealth(w.ctx, vault.Key(held.VaultKey), vault.HealthDead); err != nil {
					t.Fatal(err)
				}
			}
			if tc.change != nil {
				tc.change(w, &held)
			}
			var inner core.Indexer = failingIndexer{t}
			if tc.fell != "" {
				inner = &fakeIndexer{releases: []core.Release{keptOther()}}
			}
			var told []string
			s := w.resolver(&held, inner, func(o *Options) {
				o.KeptMissing = func(h keep.Held) { told = append(told, h.FilePath) }
			})
			s.keptCredentials = func() map[string]string { return map[string]string{keep.UsenetProvider: "set"} }
			ctx, leave := context.WithCancel(w.ctx)
			defer leave()
			if s.health = (fakeHealth{}); tc.gone {
				s.health = fakeHealth{unhealthy: map[string]bool{"one@x": true}}
			} else if tc.answer != nil {
				s.health = answeredHealth(func() error {
					if tc.leaves {
						leave()
					}
					return tc.answer
				})
			}
			res, err := w.play(s, ctx, webCaps(), nil)
			status := s.KeptPlayStatus()
			note := []string{fmt.Sprintf("%d/%d:%s", held.KeepID, held.BindingRevision, tc.notes)}
			if tc.notes == "-" {
				note = nil
			}
			if !slices.Equal(w.notes, note) || len(w.heard) != 1 && tc.fell != "proof" && tc.fell != "account" {
				t.Errorf("noted %q after %d opens, want %q", w.notes, len(w.heard), note)
			}
			if tc.fell != "" {
				if status["served"] != int64(0) || status["fellThrough"].(map[string]int64)[tc.fell] != 1 {
					t.Errorf("%v", status)
				}
				if missed := tc.gone || errors.Is(tc.answer, core.ErrArticleCorrupt); missed != (len(told) == 1 && told[0] == keptFilmPath) {
					t.Errorf("told of %q", told)
				}
				if res != nil && vault.KeyOf(res.Release) == vault.Key(held.VaultKey) && tc.gone {
					t.Error("it plays all the same")
				}
				return
			}
			if err != nil || res == nil || status["served"] != int64(1) || vault.KeyOf(res.Release) != vault.Key(held.VaultKey) || len(told) != 0 {
				t.Fatalf("%v, %v, told of %q", err, status, told)
			}
			if !res.KeptCopy {
				t.Error("nothing says that it is the kept copy")
			}
			doc, err := nzb.Parse(res.NZB)
			if err != nil {
				t.Fatal(err)
			}
			if h, named := doc.MemberHint(); !named || h.Name != keptFilmPath || len(h.Files) != 1 || doc.Files[h.Files[0]].Segments[0].MessageID != "one@x" {
				t.Errorf("names %+v", h)
			}
		})
	}
}

// Before its home release the NZB that a film is kept with passes, and no other.
func TestKeptNZBBeforeHomeRelease(t *testing.T) {
	for _, kept := range []bool{true, false} {
		setup := filmSetup()
		belowCutoff(&setup)
		early := *setup.title
		early.Year, early.Released = 0, time.Time{} // a date years after the film's own is a new edition's
		early.HomeVideoReleased = time.Now().Add(10 * 24 * time.Hour)
		setup.title = &early
		w := newKeptWorld(t, setup)
		held := w.keptPosting(false)
		if !kept {
			held.InfoHash = "nzb:" + strings.Repeat("c", 64)
		}
		if err := w.lib.MarkHealth(w.ctx, vault.Key(held.VaultKey), vault.HealthOK); err != nil {
			t.Fatal(err)
		}
		s := w.resolver(&held, &fakeIndexer{})
		s.keptCredentials = func() map[string]string { return map[string]string{keep.UsenetProvider: "set"} }
		res, err := w.play(s, w.ctx, webCaps(), nil)
		if plays := err == nil && res != nil && vault.KeyOf(res.Release) == vault.Key(held.VaultKey); plays != kept {
			t.Errorf("kept %v, plays %v: %v", kept, plays, keptSignature(s, res, err))
		}
	}
}

// answeredHealth finds nothing whole, for the reason it is given.
type answeredHealth func() error

func (h answeredHealth) Check(context.Context, []byte) (bool, error) { return false, h() }

// memberHealth finds what it is told to is broken, by the file a payload names, and so
// any payload that names none.
type memberHealth struct {
	broken string
	asked  []string
}

func (h *memberHealth) Check(_ context.Context, data []byte) (bool, error) {
	doc, err := nzb.Parse(data)
	if err != nil {
		return false, err
	}
	want, _ := doc.MemberHint()
	h.asked = append(h.asked, want.Name)
	return want.Name != "" && want.Name != h.broken, nil
}

// One post has the files of two kept episodes, and an article of one is gone. The other
// plays, whichever was asked for first, and neither one's sample stands for the other's.
func TestKeptNZBFilesApart(t *testing.T) {
	for _, name := range []string{"Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-TOP", "Boundary.Bay.S01E02E03.1080p.WEB-DL.DDP5.1.H.264-TOP"} {
		for _, brokenFirst := range []bool{true, false} {
			t.Run(fmt.Sprint(name, brokenFirst), func(t *testing.T) {
				w := newKeptWorld(t, packSetup())
				doc, layout := "<nzb>", vault.Layout{Container: "raw"}
				for i := range 2 {
					file := fmt.Sprintf("Boundary.Bay.S01E%02d.1080p.WEB-DL.DDP5.1.H.264-TOP.mkv", 2+i)
					doc += fmt.Sprintf(`<file subject="&quot;%s&quot; yEnc (1/1)" poster="A" date="1700000000"><groups><group>g</group></groups><segments><segment bytes="500" number="1">e%d@x</segment></segments></file>`, file, i)
					layout.Members = append(layout.Members, vault.Member{Name: file, Size: w.held.FileSize, Stored: true, Extents: []vault.Extent{{File: i, Size: w.held.FileSize}}})
				}
				key, err := w.lib.Put(w.ctx, vault.PutRequest{NZB: []byte(doc + "</nzb>"), Release: core.Release{ID: "post", GUID: "post", IndexerID: "ix", Name: name, Size: 2 * w.held.FileSize}})
				if err != nil {
					t.Fatal(err)
				}
				if err := w.lib.SetLayout(w.ctx, key, layout); err != nil {
					t.Fatal(err)
				}
				rec, _, err := vault.ReadRecordFrame(w.ctx, w.lib, key)
				if err != nil {
					t.Fatal(err)
				}
				other := *w.title
				other.Key, other.Episode = core.EpisodeKey(1396, 1, 2), 2
				titles, held := []*core.Title{&other, w.title}, map[core.RatingKey]keep.Held{}
				for i, title := range titles {
					h := w.held
					h.KeepID, h.TitleKey, h.Protocol, h.VaultKey, h.InfoHash, h.FilePath = int64(i+1), title.Key, keep.UsenetProtocol, string(key), string(key), layout.Members[i].Name
					_, h.PayloadCRC, _ = vault.FileSum(rec, h.FilePath)
					h.Routes = []keep.HeldRoute{{ProviderID: keep.UsenetProvider, AccountFP: "set", CredentialFP: "set", ItemID: "member", Status: keep.RoutePresent}}
					held[title.Key] = h
				}
				broken := layout.Members[1].Name
				if brokenFirst {
					slices.Reverse(titles)
				}
				s := w.resolver(&w.held, &fakeIndexer{})
				s.keptCopies = func(k core.RatingKey, into []keep.Held) []keep.Held {
					if h, ok := held[k]; ok {
						into = append(into, h)
					}
					return into
				}
				s.keptCredentials = func() map[string]string { return map[string]string{keep.UsenetProvider: "set"} }
				var told []string
				s.keptMissing = func(h keep.Held) { told = append(told, h.FilePath) }
				health := &memberHealth{broken: broken}
				s.health = health
				for range 2 {
					for _, title := range titles {
						w.title = title
						file := held[title.Key].FilePath
						served := s.KeptPlayStatus()["served"].(int64)
						res, err := w.play(s, w.ctx, webCaps(), nil)
						plays := s.KeptPlayStatus()["served"].(int64) > served
						if plays != (file != broken) {
							t.Fatalf("%s: plays %v, %+v, %v, %v", file, plays, res, err, s.KeptPlayStatus())
						}
					}
				}
				good := 0
				for _, file := range health.asked {
					if file == layout.Members[0].Name {
						good++
					}
				}
				if good != 1 || !slices.Contains(health.asked, broken) || !slices.Contains(told, broken) || slices.Contains(told, layout.Members[0].Name) {
					t.Errorf("asked for %q, told of %q", health.asked, told)
				}
			})
		}
	}
}

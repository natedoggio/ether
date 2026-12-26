package match

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// A kept Play judges the bound file under the hold's name (Held.ReleaseName).
// That is the name the file was chosen under, also when the vault already
// had a record of the torrent under another name, and that record keeps it.
func TestHoldNameIsTheChoices(t *testing.T) {
	const disc, plain = "The.Signal.1999.COMPLETE.BLURAY.1080p", "The.Signal.1999.1080p"
	for _, tc := range []struct{ name, record, found, file string }{
		{"disc image, plain record", plain, disc, "The.Signal.iso"},
		{"folder, record named as a disc", disc, plain, "BDMV/STREAM/00001.m2ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			film := core.Title{Key: j.TitleKey, Type: core.TypeMovie, Title: "The Signal", Year: 1999}
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &film, nil }
			rel := core.Release{ID: "found", IndexerID: "idx", InfoHash: rankedHash(0), Protocol: core.ProtocolTorrent, Name: tc.found}
			f := file(tc.file)
			record := rel
			record.ID, record.Name = "earlier", tc.record
			key := must(s.Vault.Put(ctx, vault.TorrentRecord(record, []vault.TorrentFile{{Path: f.Path, Size: f.Size}}, nil)))
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{rel}, nil
			}
			row := func() keep.TitleRow { return readyRow(t, s, j.KeepID) }
			sharedItem(t, &s, rel.InfoHash, f)
			j = finish(t, s, j, s.NewPass().Run(ctx, j))
			if name := vault.ReleaseFor(must(s.Vault.Entry(ctx, key))).Name; name != tc.record {
				t.Fatalf("the record is now named %q", name)
			}
			if got := row(); got.FilePath != tc.file || got.Hold.Name != tc.found || !chosenUnder(got, &film, f) {
				t.Fatalf("bound %q under %q", got.FilePath, got.Hold.Name)
			}
		})
	}
}

// Two titles on one torrent share its hold, and so the name: the last one
// written wins. When the first title's file is not chosen under the second
// one's name, a kept Play of the first no longer takes it (Play goes on with
// another release) although the title stays Ready. Bound again under its own
// name, the first one is taken again.
func TestHoldNameSharedByTwoTitles(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	first := episode
	second := episode
	second.Key, second.Episode = core.EpisodeKey(2, 1, 1), 1
	files := []debrid.KeepFile{file("E02.mkv"), file("Signal.S01E01.mkv")}
	sharedItem(t, &s, rankedHash(0), files...)
	bind := func(title *core.Title, job keep.Job, name string) {
		t.Helper()
		s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return title, nil }
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{{ID: name, IndexerID: "idx", InfoHash: rankedHash(0), Protocol: core.ProtocolTorrent, Name: name,
				Target: &core.ReleaseTarget{Season: 1, Episode: title.Episode}}}, nil
		}
		if done := finish(t, s, job, s.NewPass().Run(ctx, job)); done.Status != keep.JobDone {
			t.Fatalf("%s: %+v", name, done)
		}
	}
	taken := func() bool {
		t.Helper()
		row := readyRow(t, s, j.KeepID)
		if row.FilePath != "E02.mkv" {
			t.Fatalf("the first title is bound to %q", row.FilePath)
		}
		return chosenUnder(row, &first, files...)
	}
	bind(&first, j, "Signal.S01.1080p")
	if !taken() {
		t.Fatal("not taken under the name it was chosen under")
	}
	k := must(s.Store.Add(ctx, keep.Keep{TitleKey: second.Key, Profile: "HD"}, keep.Reason{Reason: "owner"}))
	bind(&second, leaseJob(t, s, must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))), "Signal.S01-S02.1080p")
	if row := readyRow(t, s, k.ID); !chosenUnder(row, &second, files...) {
		t.Fatalf("the second title is not taken under %q", row.Hold.Name)
	}
	if taken() {
		t.Fatal("taken under a name that does not give the season")
	}
	bind(&first, leaseJob(t, s, must(s.Store.AddJob(ctx, keep.Job{KeepID: j.KeepID, TitleKey: first.Key, Kind: keep.JobRetry}))), "Signal.S01.1080p")
	if !taken() {
		t.Fatal("not taken after it was bound again")
	}
}

// sharedItem puts one finished item of content hash with files on the
// account of s.
func sharedItem(t *testing.T, s *Sources, hash string, files ...debrid.KeepFile) {
	t.Helper()
	a := s.Inventories(t.Context())[0]
	a.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: debrid.ObservedFinished}}}
	a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return files, nil }
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	check(t, s.Store.RememberAccount(t.Context(), a.ProviderID, a.CredentialFP, a.Fingerprint, func() bool { return true }))
}

// readyRow is the one title row of keep id, which must be Ready.
func readyRow(t *testing.T, s Sources, id int64) keep.TitleRow {
	t.Helper()
	a := s.Inventories(t.Context())[0]
	for _, k := range must(s.Store.Page(t.Context(), 0, 20, keep.Evidence{Configured: map[string]string{a.ProviderID: a.CredentialFP}})).Keeps {
		if k.ID == id {
			if k.Rows[0].State.Kind != keep.Ready {
				t.Fatalf("state %s", k.Rows[0].State)
			}
			return k.Rows[0]
		}
	}
	t.Fatalf("no keep %d", id)
	return keep.TitleRow{}
}

// chosenUnder is the check a kept Play makes: under the hold's name, Keep's
// choice for the title is the bound file.
func chosenUnder(row keep.TitleRow, title *core.Title, files ...debrid.KeepFile) bool {
	list, _ := fileList(files)
	got, err := debrid.KeepChoose(list, core.Release{Name: row.Hold.Name, Target: &core.ReleaseTarget{Season: title.Season, Episode: title.Episode}}, title)
	return err == nil && got.Path == row.FilePath
}

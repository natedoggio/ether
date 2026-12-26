package match

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// cancelPut cancels the caller once its record is written.
type cancelPut struct {
	vault.ReplicaStore
	cancel func()
}

func (v cancelPut) Put(ctx context.Context, r vault.PutRequest) (vault.Key, error) {
	defer v.cancel()
	return v.ReplicaStore.Put(ctx, r)
}

// Rewriting a pack's record keeps every other title bound to it Ready, as
// long as the new record covers the exact file: whatever becomes of the job
// that rewrote it. A binding the former record did not prove stays
// unproven, and so does one whose file the record has in another size.
func TestRewriteKeepsProofs(t *testing.T) {
	const (
		added    = "a private pick added for a bound title"
		held     = "a private copy held on the account, for a new title"
		moreFile = "a file the record does not list, for a new title"
	)
	for _, via := range []string{added, held, moreFile} {
		for _, end := range []string{"success", "failed settlement", "cancelled job"} {
			t.Run(via+"/"+end, func(t *testing.T) {
				core.ForgetPrivateHashes()
				t.Cleanup(core.ForgetPrivateHashes)
				ctx := t.Context()
				s, j := execution(t)
				rel := rankedRows(1)[0]
				hash := rel.TorrentInfoHash()
				key := vault.TorrentKey(hash)
				name := func(ep int) string { return fmt.Sprintf("Signal.S01E%02d.mkv", ep) }
				var files []debrid.KeepFile
				var recorded []vault.TorrentFile
				for ep := 2; ep <= 7; ep++ {
					files = append(files, file(name(ep)))
					if ep < 7 || via != moreFile {
						recorded = append(recorded, vault.TorrentFile{Path: name(ep), Size: 1 << 30})
					}
				}
				put := func(files []vault.TorrentFile) {
					must(s.Vault.Put(core.WithExplicitPlay(ctx), vault.TorrentRecord(rel, files, nil)))
				}
				a := s.Inventories(ctx)[0]
				a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return files, nil }
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
				check(t, s.Store.RememberAccount(ctx, a.ProviderID, a.CredentialFP, a.Fingerprint, func() bool { return true }))
				keeps := map[int]int64{2: j.KeepID}
				title := func(ep int) *core.Title {
					e := episode
					e.Key, e.Episode = core.EpisodeKey(2, 1, ep), ep
					return &e
				}
				bind := func(ep int) {
					job := j
					if ep != 2 {
						k := must(s.Store.Add(ctx, keep.Keep{TitleKey: title(ep).Key, Profile: "HD"}, keep.Reason{Reason: "owner"}))
						keeps[ep] = k.ID
						job = leaseJob(t, s, must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})))
					}
					b := keep.Binding{FilePath: name(ep), FileSize: 1 << 30, BoundBy: keep.BoundByMatch}
					if !b.Verify(ctx, s.Vault, key) {
						t.Fatal("record does not cover", ep)
					}
					check(t, s.Store.Publish(ctx, job, keep.Hold{ReleaseID: rel.ID, Protocol: core.ProtocolTorrent, ContentKey: hash, VaultKey: string(key)},
						keep.Route{ProviderID: a.ProviderID, AccountFP: a.Fingerprint, ItemID: "item", Status: keep.RoutePresent, Origin: keep.OriginMatched,
							Selection: keep.Selection{Paths: []string{name(2), name(3), name(4), name(5), name(6), name(7)}}}, b))
					job = must(s.Store.Job(ctx, job.ID))
					job.Status = keep.JobDone
					must(s.Store.UpdateJob(ctx, job))
				}
				ready := func() (out []int) {
					page := must(s.Store.Page(ctx, 0, 20, keep.Evidence{Configured: map[string]string{a.ProviderID: a.CredentialFP}}))
					for ep, id := range keeps {
						for _, k := range page.Keeps {
							if k.Keep.ID == id && len(k.Rows) == 1 && k.Rows[0].State.Kind == keep.Ready {
								out = append(out, ep)
							}
						}
					}
					slices.Sort(out)
					return out
				}
				// Episode 6 was proven by an earlier record.
				put(recorded[4:5])
				bind(6)
				put(recorded)
				for ep := 2; ep <= 4; ep++ {
					bind(ep)
				}
				if got := ready(); !slices.Equal(got, []int{2, 3, 4}) {
					t.Fatalf("before: %v", got)
				}
				revisions := func() (out []int64) {
					for ep := 3; ep <= 4; ep++ {
						out = append(out, must(s.Store.Bindings(ctx, keeps[ep]))[0].Revision)
					}
					return out
				}
				before := revisions()

				// The rewrite: a private record of the same files, or one more.
				ep, row := 2, rel
				if via != added {
					ep = 7
				}
				row.Target = &core.ReleaseTarget{Season: 1, Episode: ep, PackID: "parent"}
				row.Private = via != moreFile
				row.ID, row.IndexerID, row.Name = "tracker-1", "tracker", "Signal.S01.1080p.WEB"
				s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return title(ep), nil }
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					return []core.Release{row}, nil
				}
				job := keep.Job{Kind: keep.JobAdd}
				if via == added {
					job = keep.Job{KeepID: keeps[2], TitleKey: title(2).Key, Kind: keep.JobRetry, Reason: keep.ReasonPicked, ResumeRelease: privatePick(row)}
					a.State = goneState
					s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
						check(t, authorize(ctx, id, q))
						return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
					}
				} else {
					k := must(s.Store.Add(ctx, keep.Keep{TitleKey: title(ep).Key, Profile: "HD"}, keep.Reason{Reason: "owner"}))
					job.KeepID, keeps[ep] = k.ID, k.ID
					a.Items = map[string][]debrid.KeepItem{hash: {{ID: "item", State: debrid.ObservedFinished}}}
				}
				next := leaseJob(t, s, must(s.Store.AddJob(ctx, job)))
				runCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				if end == "cancelled job" {
					s.Vault = cancelPut{s.Vault.(vault.ReplicaStore), cancel}
				}
				var told []string
				defer s.Store.OnEvidence(func(_ context.Context, keys []string) { told = append(told, keys...) })()
				_, crc := must2(vault.ReadTorrentFrame(ctx, s.Vault, key))
				r := s.NewPass().Run(runCtx, next)
				if _, now := must2(vault.ReadTorrentFrame(ctx, s.Vault, key)); now == crc {
					t.Fatalf("the record was not rewritten: %+v", r)
				}
				want := []int{2, 3, 4}
				if end == "success" {
					finish(t, s, next, r)
					if via != added {
						want = append(want, 7)
					}
				} else if r.Release != nil {
					r.Release()
				}
				if got := ready(); !slices.Equal(got, want) {
					t.Errorf("ready %v, want %v (%v)", got, want, r.Err)
				}
				if got := revisions(); !slices.Equal(got, before) {
					t.Errorf("binding revisions %v, were %v", got, before)
				}
				if !slices.Contains(told, keep.EvidenceKeep(keeps[3])) || !slices.Contains(told, keep.EvidenceKeep(keeps[4])) || slices.Contains(told, keep.EvidenceKeep(keeps[6])) {
					t.Errorf("evidence marked: %v", told)
				}
			})
		}
	}
}

func must2[A, B any](a A, b B, err error) (A, B) {
	if err != nil {
		panic(err)
	}
	return a, b
}

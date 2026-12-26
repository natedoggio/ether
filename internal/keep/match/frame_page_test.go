package match

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestBindingPinAndPayload(t *testing.T) {
	for _, private := range []bool{false, true} {
		ctx := t.Context()
		db := store.OpenTest(t)
		s := keep.NewStore(db, nil)
		v := must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
		check(t, s.RememberAccount(ctx, "p", "current", "user", func() bool { return true }))
		a := debrid.KeepInventory{ProviderID: "p", CredentialFP: "current", Fingerprint: "user", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "item", State: debrid.ObservedFinished}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file("Signal.S01E01.mkv"), file(member)}, nil
		}}
		src := Sources{Vault: v, Store: s, RemovalStarted: noRemoval, Inventories: func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }}
		var jobs []keep.Job
		for n, id := range []string{"first", "second"} {
			title := episode
			title.Episode = n + 1
			title.Key = core.EpisodeKey(2, 1, n+1)
			k := must(s.Add(ctx, keep.Keep{TitleKey: title.Key}, keep.Reason{Reason: "owner"}))
			j := leaseJob(t, src, must(s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})))
			jobs = append(jobs, j)
			rel := pack
			rel.ID, rel.Private, rel.Target = id, private, &core.ReleaseTarget{Season: 1, Episode: n + 1}
			src.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &title, nil }
			src.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{rel}, nil
			}
			r := src.NewPass().Run(ctx, j)
			if r.Publish == nil {
				t.Fatal(r)
			}
			check(t, r.Publish(ctx, s, j))
			r.Release()
			must(db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,?,'{}',1)`, title.Key, id))
		}
		for _, tc := range []struct {
			change        string
			first, second bool
		}{
			{"none", true, true}, {"unknown release", false, true}, {"different pin", false, true}, {"unavailable", false, true}, {"fallback", true, true},
			{"credential", false, false}, {"changed CRC", false, false}, {"changed frame", false, false}, {"missing", false, false},
		} {
			t.Run(tc.change, func(t *testing.T) {
				cred := "current"
				switch tc.change {
				case "unknown release":
					must(db.ExecContext(ctx, "UPDATE keep_bindings SET release_id='' WHERE keep_id=?", jobs[0].KeepID))
					defer func() {
						must(db.ExecContext(ctx, "UPDATE keep_bindings SET release_id='first' WHERE keep_id=?", jobs[0].KeepID))
					}()
				case "different pin":
					must(db.ExecContext(ctx, "UPDATE resolver_pins SET release_id='second' WHERE rating_key=?", jobs[0].TitleKey))
				case "unavailable":
					must(db.ExecContext(ctx, "UPDATE resolver_pins SET release_id='first',last_status='unhealthy' WHERE rating_key=?", jobs[0].TitleKey))
				case "fallback":
					must(db.ExecContext(ctx, "UPDATE resolver_pins SET fallback=1 WHERE rating_key=?", jobs[0].TitleKey))
				case "credential":
					cred = "new"
				case "changed CRC":
					must(v.Put(ctx, vault.TorrentRecord(pack, []vault.TorrentFile{
						{Path: "Signal.S01E01.mkv", Size: 1 << 30}, {Path: member, Size: 1 << 30}, {Path: "extra", Size: 5},
					}, nil)))
				case "changed frame":
					must(v.Put(ctx, vault.TorrentRecord(pack, []vault.TorrentFile{{Path: member, Size: 1}}, nil)))
				case "missing":
					must(db.ExecContext(ctx, "UPDATE vault_releases SET dead=1"))
				}
				p := must(s.Page(ctx, 0, 2, keep.Evidence{Configured: map[string]string{"p": cred}}))
				for i, ready := range []bool{tc.first, tc.second} {
					row := p.Keeps[i].Rows[0]
					if (row.State.Kind == keep.Ready) != ready || tc.change == "unavailable" && i == 0 && row.State.Need != keep.NeedPinUnavailable {
						t.Fatal(i, row.State)
					}
				}
			})
		}
	}
}

// With Configured only what is stored counts, and a kept file, of a torrent or an
// NZB, has to be proven. Without it the caller's word does.
func TestPageEvidenceSources(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		torrent, configured, remember, proven, ready bool
		pin                                          string
	}{
		{"legacy torrent", true, false, false, false, true, ""},
		{"stored torrent needs proof", true, true, true, false, false, ""},
		{"verified rebind", true, true, true, true, true, "selected"},
		{"the caller's word for an NZB", false, false, false, false, true, ""},
		{"stored NZB needs proof", false, true, false, false, false, ""},
		{"supplied account", false, true, false, true, true, ""},
		{"strict mismatch", false, true, true, true, false, "other"},
		{"strict match", false, true, true, true, true, "selected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			s := keep.NewStore(db, nil)
			ctx := t.Context()
			k := must(s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(10)}, keep.Reason{Reason: "owner"}))
			v := must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
			var key vault.Key
			var h keep.Hold
			if tc.torrent {
				key = must(v.Put(ctx, vault.TorrentRecord(core.Release{InfoHash: fixtureHash, Protocol: core.ProtocolTorrent}, []vault.TorrentFile{{Path: "film", Size: 10}}, nil)))
				h = keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: fixtureHash, VaultKey: "bt:" + fixtureHash}
			} else {
				key = must(v.Put(ctx, vault.PutRequest{Release: core.Release{ID: "selected", IndexerID: "idx"}, NZB: []byte(packNZB)}))
				check(t, v.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{{Name: "film", Size: 10, Stored: true, Extents: []vault.Extent{{Size: 10}}}}}))
				h = keep.Hold{ContentKey: string(key), VaultKey: string(key)}
			}
			h = must(s.PutHold(ctx, h))
			b := must(s.Bindings(ctx, k.ID))[0]
			b.HoldID, b.ReleaseID, b.BoundBy, b.FilePath, b.FileSize = h.ID, "selected", keep.BoundByMatch, "film", 10
			check(t, s.Bind(ctx, b))
			check(t, s.PutRoute(ctx, keep.Route{HoldID: h.ID, ProviderID: "p", AccountFP: "user", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{"film"}}, ItemID: "item"}))
			accounts := map[string]string{"p": "user"}
			e := keep.Evidence{Accounts: accounts, Payload: func(h keep.Hold, b keep.Binding) bool { return b.ReleaseID == "selected" && h.ReleaseID == b.ReleaseID }}
			if tc.configured {
				e.Configured = map[string]string{"other": "cred"}
			}
			if tc.remember {
				accounts["p"] = "old"
				e.Configured["p"] = "cred"
				check(t, s.RememberAccount(ctx, "p", "cred", "user", func() bool { return true }))
			}
			if tc.pin != "" {
				must(db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,?,'{}',1)`, k.TitleKey, tc.pin))
			}
			if tc.proven {
				if must(s.Page(ctx, 0, 1, e)).Keeps[0].Rows[0].State.Kind == keep.Ready {
					t.Fatal("frame alone supplied proof")
				}
				b = must(s.Bindings(ctx, k.ID))[0]
				if !b.Verify(ctx, v, key) {
					t.Fatal("missing proof")
				}
				b.FileSize++
				if err := s.Bind(ctx, b); !errors.Is(err, keep.ErrStale) {
					t.Fatal("proof moved files", err)
				}
				b.FileSize--
				check(t, s.Bind(ctx, b))
			}
			row := must(s.Page(ctx, 0, 1, e)).Keeps[0].Rows[0]
			if len(row.Routes) != 1 || (row.State.Kind == keep.Ready) != tc.ready || tc.remember && accounts["p"] != "old" {
				t.Fatal(row.State, len(row.Routes), accounts)
			}
		})
	}
}

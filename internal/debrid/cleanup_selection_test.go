package debrid

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// Real-Debrid can hold one torrent twice with different files selected. A
// copy with one episode does not make up for the copy with all three.
func TestCleanupCopyWithFewerFiles(t *testing.T) {
	db := store.OpenTest(t)
	for i, spare := range []bool{true, false} {
		t.Run(map[bool]string{true: "RemoveDuplicate", false: "RemoveConfirmed"}[spare], func(t *testing.T) {
			r := newCleanupRig(t, db, config.DebridRealDebrid, 9900+10*i)
			r.files = `"files":[{"id":1,"path":"/a.mkv","bytes":5,"selected":1},{"id":2,"path":"/b.mkv","bytes":5,"selected":1},{"id":3,"path":"/c.mkv","bytes":5,"selected":1}],"links":["https://p.invalid/1","https://p.invalid/2","https://p.invalid/3"]`
			// Older, with only the first file selected (the rig's usual copy).
			one := &cleanupCopy{id: fmt.Sprint(9900 + 10*i + 1001), state: r.state, added: r.added.Add(-time.Hour)}
			r.copies = []*cleanupCopy{one}
			p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
			if err != nil {
				t.Fatal(err)
			}
			var res CleanupResult
			if spare {
				res, err = p.duplicate(t.Context(), 0)
			} else {
				res, err = p.confirmed(t.Context(), 0, false)
			}
			if err != nil || res.Outcome == CleanupRemoved || len(r.removed) != 0 {
				t.Errorf("the copy with all three files: %+v %v, removed %v", res, err, r.removed)
			}
		})
	}
}

// The files of an item that Keep cannot record are unknown, and two such items are not the
// same for that: here only one has all of them.
func TestCleanupCopyWithUnrecordedFiles(t *testing.T) {
	db := store.OpenTest(t)
	list := func(files, selected int, path string) string {
		var out, links []string
		for i := range files {
			at := 0
			if i < selected {
				at = 1
				links = append(links, fmt.Sprintf(`"https://p.invalid/%d"`, i+1))
			}
			out = append(out, fmt.Sprintf(`{"id":%d,"path":"/%s%d.mkv","bytes":5,"selected":%d}`, i+1, path, i, at))
		}
		return `"files":[` + strings.Join(out, ",") + `],"links":[` + strings.Join(links, ",") + `]`
	}
	for i, tc := range []struct {
		name  string
		files int
		path  string
	}{{"too many", keepListMax + 1, "a"}, {"a link as a path", 3, "a://"}} {
		for j, how := range []string{"RemoveDuplicate", "RemoveConfirmed"} {
			t.Run(tc.name+", "+how, func(t *testing.T) {
				r := newCleanupRig(t, db, config.DebridRealDebrid, 8900+10*i+j)
				r.files = list(tc.files, tc.files, tc.path)
				r.copies = []*cleanupCopy{{id: fmt.Sprint(8900 + 10*i + j + 2001), state: r.state, added: r.added.Add(-time.Hour), files: list(tc.files, 1, tc.path)}}
				p, _, _, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if err != nil {
					t.Fatal(err)
				}
				var why []CleanupReason
				switch how {
				case "RemoveDuplicate":
					var res CleanupResult
					res, err = p.duplicate(t.Context(), 0)
					why = res.Reasons
				default:
					var res CleanupResult
					res, err = p.confirmed(t.Context(), 0, false)
					why = res.Reasons
				}
				if err != nil || !slices.Contains(why, CleanupFiles) || len(r.removed) != 0 {
					t.Errorf("%q %v, removed %v", why, err, r.removed)
				}
			})
		}
	}
}

// What stored records say a pinned release is.
func TestReleaseTorrents(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 69020)
	hash := func(i int) string { return fmt.Sprintf("%040x", 0xabc0+i) }
	played := func(key, hash string) {
		r.exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, key, string(Payload{Key: key, InfoHash: hash, Size: 1, Provider: "gone", Kind: r.kind, TorrentID: "1"}.Encode()))
	}
	known := func(id, key string) {
		r.exec(`INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES('source',?,?)`, id, key)
	}
	hexID := strings.Repeat("a9", 20)
	played(hexID+"|s1e1", hash(1))
	played(hexID[:39]+"a", hash(9)) // the next key
	played("a name|s1e1", hash(2))
	known("a name", "bt:"+hash(3))
	known("stored only", "bt:"+hash(4))
	known("news", "0a1b")
	got, err := r.ReleaseTorrents(t.Context(), []string{hexID, "a name", "stored only", "news", "nobody", "", "vault-bt:" + hash(5), "vault-record:0a1b"})
	want := map[string][]string{hexID: {hash(1)}, "a name": {hash(3), hash(2)}, "stored only": {hash(4)}, "news": {}, "vault-bt:" + hash(5): {hash(5)}, "vault-record:0a1b": {}}
	if err != nil || !maps.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("%v %v, want %v", got, err, want)
	}
	r.exec(`UPDATE debrid_payloads SET payload='{' WHERE release_key='a name|s1e1'`)
	if _, err := r.ReleaseTorrents(t.Context(), []string{"a name"}); err == nil {
		t.Error("a descriptor that cannot be read is passed over")
	}
	if got, err := r.ReleaseTorrents(t.Context(), []string{"stored only"}); err != nil || len(got) != 1 {
		t.Errorf("another release's descriptor counts: %v %v", got, err)
	}
	if got, err := r.ReleaseTorrents(t.Context(), []string{""}); err != nil || len(got) != 0 {
		t.Errorf("nothing asked: %v %v", got, err)
	}
}

package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
)

const backupHash = "abcdef0123456789abcdef0123456789abcdef01"

func backupFixture(t *testing.T) (*AccountBackups, context.Context, *debrid.Observation, *time.Time) {
	t.Helper()
	now := time.Unix(2000000000, 0).UTC()
	obs := &debrid.Observation{ProviderID: "account", Kind: "realdebrid", At: now, Coverage: debrid.CoverageComplete, AccountFP: "owner", CredentialFP: "private", Current: func() bool { return true }}
	b := &AccountBackups{write: writePrivateFile, actions: new(debrid.Service).RestoreActions, mayDownload: func(string) bool { return false }, can: func(string) error { return nil }, private: func(context.Context, []string) (map[string]bool, error) { return nil, nil }, dir: filepath.Join(t.TempDir(), "backups"), now: func() time.Time { return now }, read: func(context.Context, string) debrid.Observation { return *obs }}
	return b, context.WithValue(t.Context(), accessKey{}, Access{Owner: true, OwnerID: 7}), obs, &now
}

func TestAccountBackupFormat(t *testing.T) {
	b, ctx, _, _ := backupFixture(t)
	for _, tc := range []struct{ name, input, extra string }{
		{"minimal", `[{"hash":"%s","filename":"pack"}]`, ""},
		{"extended", `[{"filename":"pack","hash":"%s","provider":"realdebrid","size":43,"added":"2026-01-01T00:00:00Z"}]`, `,"size":43,"added":"2026-01-01T00:00:00Z","provider":"realdebrid"`},
		{"unknown fields", `[{"filename":"pack","hash":"%s","extra":{"data":42}}]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, _, err := b.Import(ctx, []byte(fmt.Sprintf(tc.input, strings.ToUpper(backupHash))))
			if err != nil {
				t.Fatal(err)
			}
			data, err := b.Download(ctx, id)
			want := `[{"filename":"pack","hash":"` + backupHash + `"` + tc.extra + `}]`
			if err != nil || string(data) != want {
				t.Fatalf("download %s want %s err %v", data, want, err)
			}
			var minimal []struct{ Filename, Hash string }
			if json.Unmarshal(data, &minimal) != nil || len(minimal) != 1 || minimal[0].Hash != backupHash || minimal[0].Filename != "pack" {
				t.Fatal(string(data))
			}
			if _, _, err = b.Import(ctx, data); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, raw := range []string{`{}`, `null`, `[{}]`, `[{"filename":"a","hash":"123"}]`, `[{"hash":"` + strings.Repeat("g", 40) + `"}]`, `[{"hash":"` + backupHash + `"},{}]`, `[] true`} {
		if _, _, err := b.Import(ctx, []byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestAccountBackupCapture(t *testing.T) {
	b, ctx, o, now := backupFixture(t)
	o.Rows = []debrid.ObservedItem{
		{Kind: debrid.ObservedTorrent, ID: "7", Hash: backupHash, State: debrid.ObservedFinished},
		{Kind: debrid.ObservedTorrent, ID: "8", Hash: strings.Repeat("b", 40), State: debrid.ObservedTransfer},
		{Kind: debrid.ObservedTorrent, ID: "9", Hash: backupHash, State: debrid.ObservedFinished},
	}
	display := debrid.ObservedDisplay{Name: "pack", Size: 43, Added: *now}
	o.Display = map[debrid.ObservedItem]debrid.ObservedDisplay{o.Rows[2]: display}
	o.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
		t.Error("unexpected detail read")
		return nil, errors.New("offline")
	}
	for _, reason := range []string{"manual", "scheduled", "pre-delete"} {
		*now = now.Add(time.Second)
		var id string
		var err error
		if reason == "pre-delete" {
			id, err = b.BeforeDelete(ctx, *o, o.Rows[1:])
		} else {
			id, _, err = b.Take(ctx, "account", reason)
		}
		if err != nil {
			t.Fatal(reason, err)
		}
		data, err := b.Download(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var rows []accountRow
		want := o.Rows
		if reason == "pre-delete" {
			want = want[1:]
		}
		if json.Unmarshal(data, &rows) != nil || len(rows) != len(want) {
			t.Fatal(string(data))
		}
		for i, row := range rows {
			expected := accountRow{Filename: want[i].Hash, Hash: want[i].Hash, Provider: o.Kind}
			if want[i].ID == "9" {
				expected.Filename, expected.Size, expected.Added = display.Name, display.Size, display.Added
			}
			if row != expected {
				t.Fatal(row)
			}
		}
		list, err := b.List(ctx)
		if err != nil || len(list) == 0 || list[0].ID != id || list[0].OK != (len(want) == len(o.Rows)) || list[0].Reason != reason {
			t.Fatal(list, err)
		}
	}
	*now = now.Add(6 * 24 * time.Hour)
	o.Coverage = debrid.CoveragePartial
	if _, _, err := b.Take(ctx, "account", "manual"); err != nil {
		t.Fatal(err)
	}
	list, err := b.List(ctx)
	if err != nil || len(list) != 4 || list[0].OK {
		t.Fatal(list, err)
	}
	*now = now.Add(2 * 24 * time.Hour)
	if _, _, err := b.Import(ctx, []byte("[]")); err != nil {
		t.Fatal(err)
	}
	list, err = b.List(ctx)
	if err != nil || len(list) != 3 || list[0].Reason != "import" || list[0].OK || list[2].Reason != "pre-delete" {
		t.Fatal(list, err)
	}
}

func TestAccountBackupPreDeleteFailsClosed(t *testing.T) {
	b, ctx, o, _ := backupFixture(t)
	row := debrid.ObservedItem{Kind: debrid.ObservedTorrent, ID: "7", Hash: backupHash, State: debrid.ObservedFinished}
	o.Rows = []debrid.ObservedItem{row}
	wrong := row
	wrong.ID = "8"
	if id, err := b.BeforeDelete(ctx, *o, []debrid.ObservedItem{wrong}); id != "" || err == nil {
		t.Fatal("unobserved item allowed")
	}
	if err := os.WriteFile(b.dir, []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	if id, err := b.BeforeDelete(ctx, *o, o.Rows); id != "" || err == nil {
		t.Fatal("unwritten backup allowed")
	}
}

func TestAccountBackupAccess(t *testing.T) {
	b, owner, o, _ := backupFixture(t)
	o.Rows = nil
	id, _, err := b.Take(owner, "account", "manual")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []Access{{}, {Admins: true}, {Owner: true, OwnerAPIScope: "read"}} {
		ctx := context.WithValue(t.Context(), accessKey{}, a)
		if _, _, err := b.Import(ctx, []byte("[]")); err == nil {
			t.Error("import")
		}
		if _, err := b.List(ctx); err == nil {
			t.Error("list")
		}
		if _, err := b.Download(ctx, id); err == nil {
			t.Error("download")
		}
		if _, _, err := b.Take(ctx, "account", "manual"); err == nil {
			t.Error("capture")
		}
		if _, err := b.Plan(ctx, id, "account"); err == nil {
			t.Error("plan")
		}
		if _, err := b.BeforeDelete(ctx, *o, nil); err == nil {
			t.Error("before delete")
		}
	}
	if _, err := b.Download(owner, "../"+id); err == nil {
		t.Fatal("unsafe name")
	}
}

func TestAccountBackupKeepsRecentFiles(t *testing.T) {
	b, ctx, o, now := backupFixture(t)
	o.Coverage = debrid.CoveragePartial
	o.Rows = []debrid.ObservedItem{{Kind: debrid.ObservedTorrent, ID: "7", Hash: backupHash}}
	if err := os.MkdirAll(b.dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Distinct names within the last week. A cleanup must still be able
	// to back up its own items, including on a partial reading.
	for i := range 1024 {
		name := fmt.Sprintf("v1-%019d-manual-true-%s.json", now.UnixNano()-int64(i+1), strings.Repeat("A", 26))
		if err := os.WriteFile(filepath.Join(b.dir, name), []byte("[]"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	id, err := b.BeforeDelete(ctx, *o, o.Rows)
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	list, err := b.List(ctx)
	if err != nil || len(list) != 1025 || list[0].ID != id || list[0].OK {
		t.Fatal(len(list), err)
	}
}

func TestAccountBackupPrunesOnlyAfterWrite(t *testing.T) {
	b, ctx, _, now := backupFixture(t)
	old, _, err := b.Take(ctx, "account", "manual")
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(8 * 24 * time.Hour)
	// Cancel after listing old files, before the replacement can be written.
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	b.now = func() time.Time { cancel(); return *now }
	if id, _, err := b.Take(stopped, "account", "manual"); id != "" || !errors.Is(err, context.Canceled) {
		t.Fatal(id, err)
	}
	if _, err := b.Download(ctx, old); err != nil {
		t.Fatalf("canceled save pruned the old backup: %v", err)
	}
	if _, _, err := b.Take(ctx, "account", "manual"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Download(ctx, old); err == nil {
		t.Fatal("successful save kept the expired backup")
	}
}

// A reading that failed is no backup. Without rows only a whole answer is.
func TestAccountBackupNeedsAReading(t *testing.T) {
	row := []debrid.ObservedItem{{Kind: debrid.ObservedTorrent, ID: "7", Hash: backupHash}}
	for _, tc := range []struct {
		name     string
		coverage debrid.Coverage
		rows     []debrid.ObservedItem
		saved    bool
	}{
		{"failed", debrid.CoverageFailed, nil, false},
		{"failed with rows", debrid.CoverageFailed, row, false},
		{"part without rows", debrid.CoveragePartial, nil, false},
		{"part with rows", debrid.CoveragePartial, row, true},
		{"empty account", debrid.CoverageComplete, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, ctx, o, _ := backupFixture(t)
			o.Coverage, o.Rows = tc.coverage, tc.rows
			if tc.coverage != debrid.CoverageComplete {
				o.Err = errors.New("no answer")
			}
			id, _, err := b.Take(ctx, "account", "scheduled")
			list, lerr := b.List(ctx)
			if (err == nil) != tc.saved || (id != "") != tc.saved || lerr != nil || (len(list) == 1) != tc.saved {
				t.Fatal(id, err, list, lerr)
			}
			if tc.saved && list[0].OK != (tc.coverage == debrid.CoverageComplete) {
				t.Fatal("wrong grade", list[0])
			}
		})
	}
}

// What a row may carry is one rule for a read account and an uploaded
// file: a label, never a link, tracker or key, however it is written.
func TestAccountBackupClean(t *testing.T) {
	long := strings.Repeat("xy ", 200)
	for _, tc := range []struct{ name, want string }{
		{"Some.Show.S01E02.1080p.WEB-DL.DDP5.1.H.264-GROUP", ""},
		{"[Group] A Show - 01 (BD 1080p) [ABCD1234].mkv", ""},
		{"100% Real & True.mkv", ""},
		{"Tracker.S01E01.720p.mkv", ""},
		{backupHash, ""},
		{"www.example.com - Some.Film.2020.mkv", "Some.Film.2020.mkv"},
		{"[ www.example.com ] Some.Film.2020.mkv", "Some.Film.2020.mkv"},
		{long, strings.TrimSpace(long[:255])},
		{"a\u200bb\x00c", "abc"},
		{"", "-"},
		{"magnet:?xt=urn:btih:" + backupHash, "-"},
		{"https://example.com/f?passkey=1", "-"},
		{"Film https%3A%2F%2Fexample.com%2Fx", "-"},
		{"100% https%253A%252F%252Fexample.com", "-"},
		{"https&#58;&#47;&#47;example.com", "-"},
		{`https\u003a\u002f\u002fexample.com`, "-"},
		{"h t t p : / / example . com", "-"},
		{"\uff48ttp\uff1a\uff0f\uff0fexample.com", "-"},
		{"http\u200b:\u200b//example.com", "-"},
		{"example.com/file/1", "-"},
		{"udp://t.example.com:80/announce", "-"},
		{"Film passkey=abc", "-"},
		{"Film token: abc", "-"},
		{"Film p a s s k e y = abc", "-"},
		{"Film pass key:abc", "-"},
		{"01234567 89abcdef 01234567 89abcdef", "-"},
		{"Donkey Example 1901 2160p", ""},
		{"Film 0123456789abcdef0123456789abcdef", "-"},
		{"Film 123e4567-e89b-12d3-a456-426614174000", "-"},
		{"Film aHR0cHM6Ly9leGFtcGxlLmNvbS8", "-"},
		{"Film ABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJ", "-"},
		{"https" + strings.Repeat("%25", 1) + strings.Repeat("25", 12) + "3A//x", "-"},
	} {
		want := tc.want
		switch want {
		case "":
			want = tc.name
		case "-":
			want = backupHash
		}
		b, ctx, o, _ := backupFixture(t)
		item := debrid.ObservedItem{Kind: debrid.ObservedTorrent, ID: "7", Hash: backupHash}
		o.Rows = []debrid.ObservedItem{item}
		o.Display = map[debrid.ObservedItem]debrid.ObservedDisplay{item: {Name: tc.name}}
		upload, err := json.Marshal([]map[string]any{{"filename": tc.name, "hash": backupHash, "provider": "https://example.com/?key=1", "comment": "https://example.com/?key=1"}})
		if err != nil {
			t.Fatal(err)
		}
		for by, take := range map[string]func() (string, int, error){
			"account": func() (string, int, error) { return b.Take(ctx, "account", "manual") },
			"upload":  func() (string, int, error) { return b.Import(ctx, upload) },
		} {
			id, _, err := take()
			if err != nil {
				t.Fatal(err)
			}
			data, err := b.Download(ctx, id)
			var rows []map[string]any
			if err != nil || json.Unmarshal(data, &rows) != nil || len(rows) != 1 {
				t.Fatal(string(data), err)
			}
			if rows[0]["filename"] != want {
				t.Errorf("%s, %q: got %q, want %q", by, tc.name, rows[0]["filename"], want)
			}
			if by == "upload" && len(rows[0]) != 2 {
				t.Errorf("kept %v", rows[0])
			}
		}
	}
}

// Ordinary backups and those taken before a removal each have their own
// limits: the one kind, however much of it there is, never keeps the other
// from being written. Expired files make room; others are never removed for
// it.
func TestAccountBackupLimits(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		reason, other string
		keep          time.Duration
		files         int
		bytes         int64
	}{
		{"manual", "pre-delete", 7 * day, 1024, 448 << 20},
		{"pre-delete", "manual", 90 * day, 2048, 64 << 20},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			b, ctx, o, now := backupFixture(t)
			o.Rows = []debrid.ObservedItem{{Kind: debrid.ObservedTorrent, ID: "7", Hash: backupHash}}
			if err := os.MkdirAll(b.dir, 0700); err != nil {
				t.Fatal(err)
			}
			serial := 0
			write := func(reason string, size int64) string {
				t.Helper()
				serial++
				path := filepath.Join(b.dir, fmt.Sprintf("v1-%019d-%s-true-%s.json", now.UnixNano()-int64(serial), reason, strings.Repeat("A", 26)))
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(path, size); err != nil {
					t.Fatal(err)
				}
				return path
			}
			save := func(reason string) error {
				if reason == "pre-delete" {
					_, err := b.BeforeDelete(ctx, *o, o.Rows)
					return err
				}
				_, _, err := b.Take(ctx, "account", reason)
				return err
			}
			full := func(what string) {
				t.Helper()
				if err := save(tc.reason); !errors.Is(err, ErrAccountBackupsFull) {
					t.Fatalf("%s: %v", what, err)
				}
				if err := save(tc.other); err != nil {
					t.Fatalf("%s keeps %s from being written: %v", what, tc.other, err)
				}
			}
			for range tc.files {
				write(tc.reason, 2)
			}
			full("full by number")
			if tc.reason == "manual" {
				if _, _, err := b.Import(ctx, []byte("[]")); !errors.Is(err, ErrAccountBackupsFull) {
					t.Fatal("an upload is an ordinary one:", err)
				}
			}
			if list, err := b.List(ctx); err != nil || len(list) != tc.files+1 {
				t.Fatal("a backup in date was removed", len(list), err)
			}
			*now = now.Add(tc.keep)
			if err := save(tc.reason); err != nil {
				t.Fatal("expired files make no room:", err)
			}
			big := write(tc.reason, tc.bytes)
			full("full by size")
			if err := os.Truncate(big, tc.bytes-1<<20); err != nil {
				t.Fatal(err)
			}
			if err := save(tc.reason); err != nil {
				t.Fatal("there is room:", err)
			}
		})
	}
}

// What was taken before a removal stays 90 days, since a missing item may
// only be noticed weeks later. Any other backup stays 7.
func TestAccountBackupStays(t *testing.T) {
	const day = 24 * time.Hour
	b, ctx, o, now := backupFixture(t)
	o.Rows = []debrid.ObservedItem{{Kind: debrid.ObservedTorrent, ID: "7", Hash: backupHash}}
	if _, _, err := b.Take(ctx, "account", "manual"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Import(ctx, []byte("[]")); err != nil {
		t.Fatal(err)
	}
	id, err := b.BeforeDelete(ctx, *o, o.Rows)
	if err != nil {
		t.Fatal(err)
	}
	start := *now
	for _, tc := range []struct {
		age  time.Duration
		left int
		has  bool
	}{{7 * day, 3, true}, {7*day + time.Second, 1, true}, {90 * day, 1, true}, {90*day + time.Second, 0, false}} {
		*now = start.Add(tc.age)
		if _, _, err := b.Take(ctx, "account", "scheduled"); err != nil {
			t.Fatal(err)
		}
		list, err := b.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		left := 0
		for _, info := range list {
			if info.Reason != "scheduled" {
				left++
			}
		}
		if _, err := b.Download(ctx, id); left != tc.left || (err == nil) != tc.has {
			t.Errorf("after %s: %d of the first three left, want %d; before the removal %v", tc.age, left, tc.left, err)
		}
	}
}

// An expired backup that cannot be removed does not fail the next one.
func TestAccountBackupPruneFails(t *testing.T) {
	b, ctx, _, now := backupFixture(t)
	old, _, err := b.Take(ctx, "account", "manual")
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(8 * 24 * time.Hour)
	later := *now
	b.now = func() time.Time {
		// Gone between the listing and its removal.
		if err := os.Remove(filepath.Join(b.dir, old+".json")); err != nil {
			t.Error(err)
		}
		return later
	}
	if id, _, err := b.Take(ctx, "account", "manual"); err != nil || id == "" {
		t.Fatal(id, err)
	}
}

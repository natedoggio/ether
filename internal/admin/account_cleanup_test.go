package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

// cleanupServer is a server with an account whose items the test decides about.
type cleanupServer struct {
	*accountServer
	box  *fakeBox
	dir  string
	mu   sync.Mutex
	kept map[string]bool // by hash
	// asked runs at every question of the clean-up to Keep, with its number.
	asked func(n int) error
	asks  int
}

func cleanupHash(i int) string { return fmt.Sprintf("%040x", 0xa000+i) }

func newCleanupServer(t *testing.T, hashes ...string) *cleanupServer {
	t.Helper()
	s := &cleanupServer{box: &fakeBox{owner: "me", hashes: hashes, adds: map[string]int{}}, dir: t.TempDir(), kept: map[string]bool{}}
	s.accountServer = startAccountServer(t, store.OpenTest(t), s.dir, s.box)
	s.care.pause = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	s.svc.SetKeepProtected(func(context.Context, debrid.KeepRemoval) (bool, error) { return false, nil })
	s.care.Cleanup = CleanupHost{
		Sources: debrid.CleanupSources{
			DatabaseTime: func(context.Context) (time.Time, error) { return time.Now(), nil },
			Kept: func(_ context.Context, _ uint64, items []debrid.KeptItem) (debrid.KeptNames, error) {
				return debrid.KeptNames{Looking: make([]bool, len(items)), Unnamed: debrid.CleanupUnnamed{Nameless: 3, PartlyNamed: 2}}, nil
			},
			Choices: func(context.Context, []string) ([]core.Release, []core.Release, error) {
				return []core.Release{{InfoHash: cleanupHash(99)}}, nil, nil
			},
			Held: func(_ context.Context, items []debrid.KeepRemoval) ([]bool, error) {
				s.mu.Lock()
				s.asks++
				n, asked := s.asks, s.asked
				s.mu.Unlock()
				if asked != nil {
					if err := asked(n); err != nil {
						return nil, err
					}
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				held := make([]bool, len(items))
				for i, item := range items {
					held[i] = s.kept[item.InfoHash]
				}
				return held, nil
			},
		},
		KeptFor: func(_ context.Context, hashes []string) (map[string][]core.Title, error) {
			out := map[string][]core.Title{}
			for _, h := range hashes {
				for i := range 7 {
					out[h] = append(out[h], core.Title{Key: core.RatingKey(i + 1), Type: core.TypeEpisode, ShowTitle: "Show", Title: "Part", Season: 1, Episode: i + 1})
				}
			}
			return out, nil
		},
		LastUsed: func(_ context.Context, hashes []string) (map[string]time.Time, error) {
			return map[string]time.Time{hashes[0]: time.Unix(1_750_000_000, 0)}, nil
		},
	}
	return s
}

func (s *cleanupServer) on() {
	s.t.Helper()
	s.read("PUT", "/debrid/cleanup/setting", `{"enabled":true}`, 200, nil)
}

// ask runs fn at every question from the next one on, counted from 1.
func (s *cleanupServer) ask(fn func(n int) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asks, s.asked = 0, fn
}

func (s *cleanupServer) read(method, path, body string, want int, into any) {
	s.t.Helper()
	status, _, data := s.send("owner", method, path, body)
	if status != want {
		s.t.Fatalf("%s %s: %d %s, want %d", method, path, status, data, want)
	}
	if into != nil {
		if err := json.Unmarshal(data, into); err != nil {
			s.t.Fatalf("%s: %v", data, err)
		}
	}
}

type cleanupPreviewAnswer struct {
	ID       string
	Complete bool
	Most     int
	// What Kept said of titles without a name.
	Nameless       int
	NamelessWhy    string
	PartlyNamed    int
	PartlyNamedWhy string
	Totals         map[string]cleanupTotal
}

func (s *cleanupServer) preview() cleanupPreviewAnswer {
	s.t.Helper()
	var out cleanupPreviewAnswer
	s.read("POST", "/debrid/cleanup/preview", `{"account":"box"}`, 201, &out)
	return out
}

type cleanupConfirmAnswer struct {
	Token, Message string
	NoCopyLeft     int
	Items          []cleanupChoiceView
	Totals         map[string]cleanupTotal
	Error          struct{ Code string }
}

func (s *cleanupServer) confirm(preview, items string, want int) cleanupConfirmAnswer {
	s.t.Helper()
	var out cleanupConfirmAnswer
	s.read("POST", "/debrid/cleanup/preview/"+preview+"/confirm", `{"items":`+items+`}`, want, &out)
	return out
}

func (s *cleanupServer) ended() accountAnswer {
	s.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if got := s.call("GET", "/debrid/cleanup", "", 200); !slices.Contains([]string{"running", "waiting", "stopping"}, got.State) {
			return got
		} else if time.Now().After(deadline) {
			s.t.Fatalf("the clean-up stays %+v", got)
		}
	}
}

// deleted are the ids the service was asked to delete.
func (s *cleanupServer) deleted() []int {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	return slices.Sorted(maps.Keys(s.box.gone))
}

// The calls a page makes, in their order, from the switch to the removal.
func TestAccountCleanupAPI(t *testing.T) {
	// Two free ones, three copies of one torrent, a kept and a pinned one.
	s := newCleanupServer(t, cleanupHash(0), cleanupHash(1), cleanupHash(2), cleanupHash(2), cleanupHash(2), cleanupHash(3), cleanupHash(99))
	s.kept[cleanupHash(3)] = true
	const start = "/debrid/cleanup/preview"
	enabled := func() bool {
		t.Helper()
		var out struct{ Enabled *bool }
		s.read("GET", "/debrid/cleanup/setting", "", 200, &out)
		return *out.Enabled
	}
	code := func() string {
		t.Helper()
		var out struct {
			Accounts []struct{ NoCleanup *struct{ Code string } }
		}
		if s.read("GET", "/debrid/accounts", "", 200, &out); out.Accounts[0].NoCleanup == nil {
			return ""
		}
		return out.Accounts[0].NoCleanup.Code
	}
	if enabled() || code() != "cleanup_off" {
		t.Fatal("the clean-up is on by itself")
	}
	s.refused("POST", start, `{"account":"box"}`, "cleanup_off", 409)
	// No other save of the settings turns it on, or off.
	s.read("PUT", "/config/debrid", `{"accountCleanup":true}`, 200, nil)
	var document struct{ Config map[string]json.RawMessage }
	s.read("GET", "/config", "", 200, &document)
	var section map[string]any
	if err := json.Unmarshal(document.Config["debrid"], &section); err != nil {
		t.Fatal(err)
	}
	section["accountCleanup"] = true
	document.Config["debrid"], _ = json.Marshal(section)
	full, _ := json.Marshal(map[string]any{"config": document.Config})
	s.read("PUT", "/config", string(full), 200, nil)
	if enabled() {
		t.Fatal("a save of the settings turned it on")
	}
	s.refused("PUT", "/debrid/cleanup/setting", `{}`, "invalid_request", 400)
	s.on()
	s.read("PUT", "/config/debrid", `{"accountCleanup":false}`, 200, nil)
	if !enabled() || code() != "" {
		t.Fatal("a save of the settings turned it off")
	}

	s.refused("POST", start, `{"account":"other"}`, "account_not_found", 404)
	preview := s.preview()
	size := func(n int) cleanupTotal { return cleanupTotal{n, int64(43 * n)} }
	if want := map[string]cleanupTotal{"all": size(7), "removable": size(5), "used": {}, "kept": size(1), "other": size(1), "spare": size(2)}; !preview.Complete || preview.Nameless != 3 || preview.NamelessWhy != namelessNote(3) || preview.PartlyNamed != 2 || preview.PartlyNamedWhy != partlyNamedNote(2) || !maps.Equal(preview.Totals, want) {
		t.Fatalf("preview %+v", preview)
	}
	items := start + "/" + preview.ID
	// The one that stays is refused with its reason, and so is a last copy.
	no := s.confirm(preview.ID, `[{"index":5,"ask":"remove","used":true},{"index":6,"ask":"remove"},{"index":0,"ask":"remove"}]`, 409)
	if no.Error.Code != "cannot_remove" || no.Token != "" || len(no.Items) != 2 || no.Items[0].Index != 5 || !slices.Equal(no.Items[0].Reasons, []debrid.CleanupReason{debrid.CleanupKept}) ||
		!slices.Equal(no.Items[1].Reasons, []debrid.CleanupReason{debrid.CleanupPinned}) || no.Items[0].Name != "pack 5" ||
		no.Items[0].Why != "a kept title has it; the preview does not show it as only used before" || no.Items[1].Why != "a pin names it" {
		t.Fatalf("refused %+v", no)
	}
	if no = s.confirm(preview.ID, `[{"index":2,"ask":"remove"},{"index":3,"ask":"remove"},{"index":4,"ask":"remove"}]`, 409); len(no.Items) != 1 || !no.Items[0].LastCopy || no.Items[0].Why != "no copy of it would be left" {
		t.Fatalf("the last copy %+v", no)
	}
	for _, body := range []string{`{}`, `{"items":[]}`, `{"items":[{"index":0}]}`, `{"items":[{"index":99,"ask":"remove"}]}`} {
		s.refused("POST", items+"/confirm", body, "cannot_remove", 409)
	}
	for _, body := range []string{`{"items":[{"ask":"remove"}]}`, `{"items":[null]}`, `{"items":[{"index":1.5,"ask":"remove"}]}`} {
		s.refused("POST", items+"/confirm", body, "invalid_request", 400)
	}
	yes := s.confirm(preview.ID, `[{"index":0,"ask":"remove"},{"index":2,"ask":"last"},{"index":3,"ask":"remove"},{"index":4,"ask":"spare"}]`, 200)
	if !strings.Contains(yes.Message, " "+namelessNote(3)+". "+partlyNamedNote(2)+". ") || yes.Token == "" || len(yes.Items) != 4 || yes.Items[1].Name != "pack 2" || yes.Totals["all"] != size(4) || yes.Totals["last"] != size(1) || yes.Totals["spare"] != size(1) || yes.Totals["remove"] != size(2) {
		t.Fatalf("confirmation %+v", yes)
	}
	if len(s.deleted()) != 0 {
		t.Fatal("deleted before the confirmation")
	}
	s.refused("POST", "/debrid/cleanup", `{}`, "invalid_request", 400)
	s.refused("POST", "/debrid/cleanup", `{"token":"x"}`, "not_confirmed", 410)
	var begun struct{ State, Backup string }
	s.read("POST", "/debrid/cleanup", `{"token":"`+yes.Token+`"}`, 202, &begun)
	if begun.State != "running" || begun.Backup == "" {
		t.Fatalf("begun %+v", begun)
	}
	got := s.ended()
	if got.State != "finished" || got.Chosen != 4 || got.Sent != 4 || got.Remaining != 0 || got.Outcomes["removed"] != 4 || got.Token != "" {
		t.Fatalf("ended %+v", got)
	}
	if !slices.Equal(s.deleted(), []int{10, 12, 13, 14}) {
		t.Fatalf("deleted %v", s.deleted())
	}
	s.refused("POST", "/debrid/cleanup", `{"token":"`+yes.Token+`"}`, "not_confirmed", 410)
	s.refused("GET", items+"/items", "", "preview_expired", 410)
	// What went is in the backup and in the log.
	_, _, file := s.send("owner", "GET", "/debrid/backups/"+begun.Backup, "")
	if n := strings.Count(string(file), `"hash"`); n != 4 || !strings.Contains(string(file), cleanupHash(0)) || !strings.Contains(begun.Backup, "pre-delete") {
		t.Errorf("backup %s: %s", begun.Backup, file)
	}
	if log := s.told(); len(log) != 4 || log[0] != "0 removed: pack 0" {
		t.Errorf("log %q", log)
	}
	var rows struct {
		Rows []cleanupRowView
		Next *int
	}
	s.read("GET", "/debrid/cleanup/rows?after=0&limit=2", "", 200, &rows)
	if len(rows.Rows) != 2 || rows.Rows[0].Index != 2 || rows.Rows[0].Ask != "last" || rows.Rows[0].Outcome != "removed" || rows.Next == nil || *rows.Next != 3 {
		t.Errorf("rows %+v", rows)
	}
	// The restore has its own state, and its place is free again.
	if got := s.call("GET", "/debrid/restore", "", 200); got.State != "none" {
		t.Errorf("restore %+v", got)
	}
	if again := s.preview(); again.Totals["all"] != size(3) {
		t.Errorf("after it %+v", again)
	}
}

// The confirmation says of every torrent whether a copy stays once the whole
// choice is gone, also of one that is there once.
func TestAccountCleanupSays(t *testing.T) {
	// One that is there once, and three copies of another; row 1 is the one that stays.
	s := newCleanupServer(t, cleanupHash(0), cleanupHash(1), cleanupHash(1), cleanupHash(1))
	s.on()
	preview := s.preview().ID
	start, end := " will be deleted from Home box. ", " "+namelessNote(3)+". "+partlyNamedNote(2)+". They are backed up first. Each is looked at once more before it goes, now also by the names of its files, and stays if anything can need it."
	for name, tc := range map[string]struct {
		items, says string
		gone        int
	}{
		"there once":           {`{"index":0,"ask":"remove"}`, "1 item" + start + "1 torrent will have no copy left there.", 1},
		"one of three":         {`{"index":2,"ask":"remove"}`, "1 item" + start + "Another copy stays there.", 0},
		"the spares":           {`{"index":2,"ask":"spare"},{"index":3,"ask":"spare"}`, "2 items" + start + "Of each another copy stays there.", 0},
		"a spare and the last": {`{"index":1,"ask":"last"},{"index":3,"ask":"spare"},{"index":2,"ask":"spare"}`, "3 items" + start + "1 torrent will have no copy left there.", 1},
		"once, and a spare":    {`{"index":0,"ask":"remove"},{"index":2,"ask":"spare"}`, "2 items" + start + "1 torrent will have no copy left there. Of 1 item another copy stays.", 1},
		"everything":           {`{"index":0,"ask":"remove"},{"index":1,"ask":"last"},{"index":2,"ask":"remove"},{"index":3,"ask":"remove"}`, "4 items" + start + "2 torrents will have no copy left there.", 2},
	} {
		got := s.confirm(preview, "["+tc.items+"]", 200)
		if got.Message != tc.says+end || got.NoCopyLeft != tc.gone {
			t.Errorf("%s: %d, %q", name, got.NoCopyLeft, got.Message)
		}
		for _, it := range got.Items {
			if it.CopyStays == nil || *it.CopyStays != (it.Index != 0 && tc.gone == 0 || it.Index != 0 && name == "once, and a spare") {
				t.Errorf("%s: row %d %v", name, it.Index, it.CopyStays)
			}
		}
	}
}

// Two confirmations of one preview at once, and one beside the start of another:
// one choice counts, whole, and nothing goes that it does not name.
func TestAccountCleanupAtOnce(t *testing.T) {
	s := newCleanupServer(t, cleanupHash(0), cleanupHash(1), cleanupHash(1), cleanupHash(2))
	s.on()
	owner := context.WithValue(t.Context(), accessKey{}, Access{Owner: true, OwnerID: 44})
	choices := [][]debrid.CleanupChoice{{{Row: 0, Ask: debrid.CleanupAskRemove}}, {{Row: 2, Ask: debrid.CleanupAskSpare}, {Row: 3, Ask: debrid.CleanupAskRemove}}}
	ids := [][]int{{10}, {12, 13}}
	preview := s.preview().ID
	tokens := make([]string, 2)
	var both sync.WaitGroup
	for i := range tokens {
		both.Go(func() {
			var err error
			if _, tokens[i], _, err = s.care.ConfirmCleanup(owner, preview, choices[i]); err != nil {
				t.Error(err)
			}
		})
	}
	both.Wait()
	snap, err := s.care.snapshot(owner, preview)
	if err != nil {
		t.Fatal(err)
	}
	good := 0
	if _, ok := snap.preview.Asked(44, tokens[1]); ok {
		good = 1
	}
	if _, err := s.care.StartCleanup(owner, tokens[1-good]); !errors.Is(err, debrid.ErrCleanupUnconfirmed) {
		t.Fatalf("the choice that was replaced: %v", err)
	}
	// It is too late, or it ends the confirmation that is being sent back.
	both.Go(func() { _, _, _, _ = s.care.ConfirmCleanup(owner, preview, choices[1-good]) })
	_, err = s.care.StartCleanup(owner, tokens[good])
	both.Wait()
	want := ids[good]
	if err != nil {
		want = nil
	}
	if got := s.ended(); err != nil && !errors.Is(err, debrid.ErrCleanupUnconfirmed) || !slices.Equal(s.deleted(), want) || got.Sent != len(want) {
		t.Errorf("%v: %+v, deleted %v, want %v", err, got, s.deleted(), want)
	}
}

// The list is what the preview read: searched, filtered, sorted and paged
// without another request.
func TestAccountCleanupList(t *testing.T) {
	hashes := make([]string, 12)
	for i := range hashes {
		hashes[i] = cleanupHash(i)
	}
	hashes[11] = hashes[10]
	s := newCleanupServer(t, hashes...)
	s.kept[hashes[1]] = true
	// Ether played this one before.
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO debrid_torrents(provider_id,info_hash,torrent_id,checked_at) VALUES('gone',?,'12',1)`, hashes[2]); err != nil {
		t.Fatal(err)
	}
	s.on()
	preview := s.preview()
	s.box.mu.Lock()
	asked := len(s.box.calls)
	s.box.mu.Unlock()
	type list struct {
		Items    []cleanupItemView
		Matching cleanupTotal
		Totals   map[string]cleanupTotal
		Next     *int
	}
	get := func(query string) (out list, rows []int) {
		t.Helper()
		s.read("GET", "/debrid/cleanup/preview/"+preview.ID+"/items?"+query, "", 200, &out)
		for _, it := range out.Items {
			rows = append(rows, it.Index)
		}
		return out, rows
	}
	for query, want := range map[string][]int{
		"":                              {0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, // all of one size: as listed
		"q=PACK%201":                    {1, 10, 11},
		"q=nothing":                     nil,
		"filter=kept":                   {1},
		"filter=used":                   {2},
		"filter=other":                  nil,
		"filter=removable&q=pack%201":   {10, 11},
		"filter=spare":                  {11},
		"sort=name&order=desc&limit=2":  {9, 8},
		"sort=name&order=asc&limit=3":   {0, 1, 10},
		"sort=added&offset=10&limit=10": {10, 11},
		"offset=50":                     nil,
	} {
		if _, rows := get(query); !slices.Equal(rows, want) {
			t.Errorf("%q lists %v, want %v", query, rows, want)
		}
	}
	page, _ := get("q=pack%201&limit=2")
	if page.Matching.Items != 3 || page.Next == nil || *page.Next != 2 || page.Totals["kept"].Items != 1 || page.Totals["all"].Items != 3 || page.Totals["used"].Items != 0 {
		t.Errorf("page %+v", page)
	}
	kept, _ := get("filter=kept")
	if it := kept.Items[0]; it.KeptForCount != 7 || len(it.KeptFor) != cleanupTitlesMax || it.KeptFor[0].ShowTitle != "Show" || it.KeptFor[0].Key != "1" || it.State != "finished" || it.AddedAt.Year() != 2026 || it.Copies != 1 {
		t.Errorf("kept %+v", it)
	}
	used, _ := get("filter=used")
	if it := used.Items[0]; !slices.Equal(it.Reasons, []debrid.CleanupReason{debrid.CleanupUsedBefore}) || it.LastUsedAt.Unix() != 1_750_000_000 || it.KeptFor != nil {
		t.Errorf("used %+v", it)
	}
	if spare, _ := get("filter=spare"); spare.Items[0].Copies != 2 || spare.Items[0].Group != cleanupRemovable {
		t.Errorf("spare %+v", spare.Items)
	}
	for _, query := range []string{"filter=x", "sort=x", "order=x", "limit=0", "limit=99999", "offset=-1"} {
		s.refused("GET", "/debrid/cleanup/preview/"+preview.ID+"/items?"+query, "", "invalid_request", 400)
	}
	// Used before needs its own word, and the answer counts it apart.
	if no := s.confirm(preview.ID, `[{"index":2,"ask":"remove"}]`, 409); !slices.Equal(no.Items[0].Reasons, []debrid.CleanupReason{debrid.CleanupUsedBefore}) {
		t.Errorf("used, not set aside: %+v", no)
	}
	if yes := s.confirm(preview.ID, `[{"index":2,"ask":"remove","used":true},{"index":0,"ask":"remove"}]`, 200); yes.Totals["used"].Items != 1 || !yes.Items[0].Used || !strings.Contains(yes.Message, " Ether has added or played 1 of them before.") {
		t.Errorf("used, set aside: %+v", yes)
	}
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	if len(s.box.calls) != asked {
		t.Errorf("asked the provider: %v", s.box.calls[asked:])
	}
}

// Nothing is deleted, whatever a page sends, without the switch, the whole
// confirmation and the backup.
func TestAccountCleanupRefusals(t *testing.T) {
	const one = `[{"index":0,"ask":"remove"}]`
	begin := func(s *cleanupServer) string { return s.confirm(s.preview().ID, one, 200).Token }
	sent := func(s *cleanupServer, token, code string, status int) {
		s.t.Helper()
		s.refused("POST", "/debrid/cleanup", `{"token":"`+token+`"}`, code, status)
	}
	for name, try := range map[string]func(s *cleanupServer){
		"switched off after the preview": func(s *cleanupServer) {
			preview := s.preview()
			s.read("PUT", "/debrid/cleanup/setting", `{"enabled":false}`, 200, nil)
			s.refused("POST", "/debrid/cleanup/preview/"+preview.ID+"/confirm", `{"items":`+one+`}`, "cleanup_off", 409)
			s.refused("GET", "/debrid/cleanup/preview/"+preview.ID+"/items", "", "cleanup_off", 409)
		},
		"switched off after the confirmation was asked for": func(s *cleanupServer) {
			token := begin(s)
			s.read("PUT", "/debrid/cleanup/setting", `{"enabled":false}`, 200, nil)
			sent(s, token, "cleanup_off", 409)
		},
		"another owner": func(s *cleanupServer) {
			token := begin(s)
			other := context.WithValue(t.Context(), accessKey{}, Access{Owner: true, OwnerID: 9})
			if _, err := s.care.StartCleanup(other, token); !errors.Is(err, debrid.ErrCleanupUnconfirmed) {
				t.Error(err)
			}
			if _, err := s.care.StartCleanup(t.Context(), token); err == nil {
				t.Error("nobody can confirm")
			}
		},
		"a newer preview": func(s *cleanupServer) {
			token := begin(s)
			s.preview()
			sent(s, token, "not_confirmed", 410)
		},
		"a newer choice": func(s *cleanupServer) {
			preview := s.preview()
			token := s.confirm(preview.ID, one, 200).Token
			s.confirm(preview.ID, `[{"index":1,"ask":"remove"}]`, 200)
			sent(s, token, "not_confirmed", 410)
		},
		"no backup": func(s *cleanupServer) {
			token := begin(s)
			s.care.backups.write = func(string, []byte) error { return context.DeadlineExceeded } // not a wait
			sent(s, token, "backup_failed", 500)
			sent(s, token, "not_confirmed", 410)
		},
		"no note": func(s *cleanupServer) {
			token := begin(s)
			write := s.care.backups.write
			s.care.backups.write = func(path string, data []byte) error {
				if strings.HasSuffix(path, "-under-way") {
					return errors.New("no room")
				}
				return write(path, data)
			}
			sent(s, token, "not_noted", 500)
		},
		"a restore runs": func(s *cleanupServer) {
			token := begin(s)
			s.care.mu.Lock()
			back := s.care.take(newJobRun(jobRestore, "box", "Home box", time.Now()))
			s.care.mu.Unlock()
			sent(s, token, "restore_running", 409)
			s.refused("POST", "/debrid/cleanup/preview", `{"account":"box"}`, "restore_running", 409)
			s.care.mu.Lock()
			back()
			s.care.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newCleanupServer(t, cleanupHash(0), cleanupHash(1))
			s.on()
			try(s)
			if got := s.call("GET", "/debrid/cleanup", "", 200); got.State != "none" || len(s.deleted()) != 0 {
				t.Errorf("%+v, deleted %v", got, s.deleted())
			}
		})
	}
}

// settledCleaner tells when somebody begins to wait for the deletes that have left, with what
// one who cannot wait is told then.
type settledCleaner struct {
	accountCleaner
	asked   chan error
	settled atomic.Bool
}

func (c *settledCleaner) CleanupSettled(ctx context.Context) error {
	gone, stop := context.WithCancel(ctx)
	stop()
	c.asked <- c.accountCleaner.CleanupSettled(gone)
	err := c.accountCleaner.CleanupSettled(ctx)
	c.settled.Store(true)
	return err
}

// What ends a clean-up in the middle: what is left stays, and says so.
func TestAccountCleanupEnds(t *testing.T) {
	const all = `[{"index":0,"ask":"remove"},{"index":1,"ask":"remove"},{"index":2,"ask":"remove"}]`
	run := func(t *testing.T) (*cleanupServer, func() accountAnswer) {
		s := newCleanupServer(t, cleanupHash(0), cleanupHash(1), cleanupHash(2))
		s.on()
		token := s.confirm(s.preview().ID, all, 200).Token
		return s, func() accountAnswer {
			s.call("POST", "/debrid/cleanup", `{"token":"`+token+`"}`, 202)
			return s.ended()
		}
	}
	left := func(t *testing.T, s *cleanupServer, got accountAnswer, state, code string, deleted ...int) {
		t.Helper()
		if got.State != state || (got.Error == nil) != (code == "") || code != "" && got.Error.Code != code || !slices.Equal(s.deleted(), deleted) ||
			got.Sent != len(deleted) || got.Outcomes["removed"] != len(deleted) || got.Remaining != 3-len(deleted) || got.Outcomes["pending"] != got.Remaining || got.Token != "" {
			t.Errorf("%+v %+v, deleted %v", got, got.Error, s.deleted())
		}
	}
	t.Run("switched off", func(t *testing.T) {
		s, start := run(t)
		s.box.onGone = func(int) {
			if err := s.cfg.Update(func(c *config.Config) error { c.SetAccountCleanup(false); return nil }); err != nil {
				t.Error(err)
			}
		}
		left(t, s, start(), "stopped", "", 10)
	})
	t.Run("switched off and on while it waits", func(t *testing.T) {
		s, start := run(t)
		s.ask(func(int) error { return core.ErrWaitingForSlot })
		s.care.pause = func(ctx context.Context, _ time.Duration) error {
			for _, on := range []bool{false, true} {
				if err := s.cfg.Update(func(c *config.Config) error { c.SetAccountCleanup(on); return nil }); err != nil {
					t.Error(err)
				}
			}
			s.ask(nil)
			return ctx.Err()
		}
		left(t, s, start(), "stopped", "")
	})
	t.Run("switched off by its route while it waits", func(t *testing.T) {
		s := newCleanupServer(t, cleanupHash(0), cleanupHash(1), cleanupHash(2))
		s.on()
		token := s.confirm(s.preview().ID, all, 200).Token
		s.ask(func(int) error { return core.ErrWaitingForSlot })
		waits := make(chan struct{})
		s.care.pause = func(ctx context.Context, _ time.Duration) error { // for hours
			close(waits)
			<-ctx.Done()
			return ctx.Err()
		}
		s.call("POST", "/debrid/cleanup", `{"token":"`+token+`"}`, 202)
		<-waits
		s.read("PUT", "/debrid/cleanup/setting", `{"enabled":false}`, 200, nil)
		left(t, s, s.ended(), "stopped", "")
	})
	t.Run("switched off while a delete is under way", func(t *testing.T) {
		s, start := run(t)
		waits := &settledCleaner{accountCleaner: s.care.cleaner, asked: make(chan error)}
		s.care.cleaner = waits
		off := make(chan struct{})
		s.box.onGone = func(int) {
			go func() {
				defer close(off)
				s.read("PUT", "/debrid/cleanup/setting", `{"enabled":false}`, 200, nil)
				if !waits.settled.Load() {
					t.Error("the answer came before that of the delete")
				}
			}()
			select {
			case err := <-waits.asked:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("a delete is under way, and nobody has to wait for it: %v", err)
				}
			case <-off: // it did not wait
			}
			if s.svc.Config().AccountCleanup {
				t.Error("it waits before it is off")
			}
		}
		left(t, s, start(), "stopped", "", 10)
		<-off
	})
	t.Run("the service does not answer", func(t *testing.T) {
		s, start := run(t)
		failed, asked := 0, 0
		s.box.mu.Lock()
		s.box.fails = func(path string) bool { asked++; failed++; return failed == 1 }
		s.box.mu.Unlock()
		pauses := 0
		s.care.pause = func(ctx context.Context, _ time.Duration) error {
			s.box.mu.Lock()
			defer s.box.mu.Unlock()
			if pauses++; pauses == 1 && asked != 1 {
				t.Errorf("%d requests before it waits", asked)
			}
			return ctx.Err()
		}
		left(t, s, start(), "finished", "", 10, 11, 12)
		if log := s.told(); pauses != 1 || len(log) != 3 || !strings.HasSuffix(log[0], "pack 0") || !strings.HasSuffix(log[2], "pack 2") {
			t.Errorf("%d waits, order %q", pauses, log)
		}
	})
	t.Run("it cannot be read after a removal", func(t *testing.T) {
		s, start := run(t)
		s.box.onGone = func(int) {
			s.box.mu.Lock()
			defer s.box.mu.Unlock()
			s.box.hashes[1] = ""
		}
		got := start()
		if got.State != "failed" || got.Error == nil || strings.Contains(got.Error.Message, "Nothing was") || !strings.HasPrefix(got.Message, "Removed: 1 of 3 items.") {
			t.Errorf("%+v %+v", got, got.Error)
		}
	})
	t.Run("stopped while the last answer is lost", func(t *testing.T) {
		s, start := run(t)
		deletes := 0
		s.box.mu.Lock()
		s.box.fails = func(path string) bool {
			if !strings.HasSuffix(path, "/controltorrent") {
				return false
			}
			if deletes++; deletes == 3 {
				s.care.stop(jobCleanup)
			}
			return deletes == 3
		}
		s.box.mu.Unlock()
		if got := start(); got.State != "stopped" || got.Outcomes["unclear"] != 1 || !strings.HasPrefix(got.Message, "Removed: 2 of 3 items. Not clear: 1.") {
			t.Errorf("%+v", got)
		}
	})
	t.Run("the last answer is not clear", func(t *testing.T) {
		s, start := run(t)
		deletes := 0
		s.box.mu.Lock()
		s.box.fails = func(path string) bool {
			if strings.HasSuffix(path, "/controltorrent") {
				deletes++
			}
			return deletes == 3
		}
		s.box.mu.Unlock()
		if got := start(); got.State != "failed" || got.Error == nil || got.Remaining != 0 || got.Outcomes["removed"] != 2 || got.Outcomes["unclear"] != 1 {
			t.Errorf("%+v %+v", got, got.Error)
		}
	})
	t.Run("one is in use", func(t *testing.T) {
		s, start := run(t)
		// Somebody else's removal of the first one's torrent is not settled yet.
		if _, err := s.db.ExecContext(t.Context(), `INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,purpose,state,sent_at,item_id,item_kind,remove_state) VALUES('other','gone','torbox','gone',?,'i','owner-confirmed','not-added',1,'99','torrent','removing')`, cleanupHash(0)); err != nil {
			t.Fatal(err)
		}
		s.care.pause = func(ctx context.Context, _ time.Duration) error {
			_, err := s.db.ExecContext(ctx, `UPDATE debrid_claims SET remove_state='kept' WHERE claim_id='other'`)
			return err
		}
		left(t, s, start(), "finished", "", 10, 11, 12)
		if log := s.told(); len(log) != 3 || !strings.HasSuffix(log[0], "pack 1") || !strings.HasSuffix(log[2], "pack 0") {
			t.Errorf("order %q", log)
		}
	})
	t.Run("stopped", func(t *testing.T) {
		s, start := run(t)
		s.box.onGone = func(n int) {
			if n == 2 {
				s.care.stop(jobCleanup)
			}
		}
		got := start()
		if len(s.deleted()) != 2 || got.State != "stopped" || got.Remaining != 1 {
			t.Errorf("%+v, deleted %v", got, s.deleted())
		}
	})
	t.Run("not recorded", func(t *testing.T) {
		s, start := run(t)
		s.care.audit = &auditSink{fails: func(int) bool { return true }}
		got := start()
		left(t, s, got, "failed", "not_recorded", 10)
		if got.NotRecorded == nil || got.NotRecorded.Name != "pack 0" {
			t.Errorf("%+v", got.NotRecorded)
		}
	})
	t.Run("the database has to wait", func(t *testing.T) {
		s, start := run(t)
		s.ask(func(n int) error {
			if n == 1 {
				return core.ErrWaitingForSlot
			}
			return nil
		})
		left(t, s, start(), "finished", "", 10, 11, 12)
		if log := s.told(); len(log) != 3 || !strings.HasSuffix(log[0], "pack 0") || !strings.HasSuffix(log[2], "pack 2") {
			t.Errorf("order %q", log)
		}
	})
	t.Run("nothing ever changes", func(t *testing.T) {
		s, start := run(t)
		s.ask(func(int) error { return core.ErrWaitingForSlot })
		left(t, s, start(), "failed", "nothing_changes")
	})
	t.Run("kept meanwhile", func(t *testing.T) {
		s, start := run(t)
		s.kept[cleanupHash(1)] = true
		got := start()
		if got.State != "finished" || got.Outcomes["skipped"] != 1 || got.Outcomes["removed"] != 2 || !slices.Equal(s.deleted(), []int{10, 12}) {
			t.Fatalf("%+v, deleted %v", got, s.deleted())
		}
		var rows struct{ Rows []cleanupRowView }
		s.read("GET", "/debrid/cleanup/rows?after=0", "", 200, &rows)
		if !slices.Equal(rows.Rows[0].Reasons, []debrid.CleanupReason{debrid.CleanupKept}) || rows.Rows[0].Outcome != "skipped" {
			t.Errorf("rows %+v", rows.Rows)
		}
	})
	t.Run("the server ends", func(t *testing.T) {
		s, _ := run(t)
		token := s.confirm(s.preview().ID, all, 200).Token
		going := make(chan struct{})
		s.box.onGone = func(int) {
			go s.end()
			<-s.server.Done()
			close(going)
		}
		var begun struct{ Backup string }
		s.read("POST", "/debrid/cleanup", `{"token":"`+token+`"}`, 202, &begun)
		<-going
		s.end()
		if !slices.Equal(s.deleted(), []int{10}) {
			t.Fatalf("deleted %v", s.deleted())
		}
		s.box.onGone = nil
		next := startAccountServer(t, s.db, s.dir, s.box)
		if got := next.call("GET", "/debrid/cleanup", "", 200); got.State != "interrupted" || got.Chosen != 3 || !strings.Contains(got.Message, "Their backup is "+begun.Backup+".") || begun.Backup == "" {
			t.Errorf("after the restart %+v", got)
		}
		if got := next.call("GET", "/debrid/restore", "", 200); got.State != "none" {
			t.Errorf("the restore after it %+v", got)
		}
		next.call("POST", "/debrid/cleanup/stop", "", 200)
		if _, err := os.Stat(filepath.Join(s.dir, "account-backups", "cleanup-under-way")); !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
}

// One confirmation covers 50 items and no more, and the preview says so.
func TestAccountCleanupMost(t *testing.T) {
	hashes := make([]string, debrid.CleanupChoiceMax+1)
	chosen := make([]string, len(hashes))
	for i := range hashes {
		hashes[i], chosen[i] = cleanupHash(1000+i), fmt.Sprintf(`{"index":%d,"ask":"remove"}`, i)
	}
	s := newCleanupServer(t, hashes...)
	s.on()
	shown := s.preview()
	if shown.Most != 50 {
		t.Errorf("the preview says %d", shown.Most)
	}
	preview := shown.ID
	if no := s.confirm(preview, "["+strings.Join(chosen, ",")+"]", 409); no.Error.Code != "too_many_chosen" || len(no.Items) != 0 {
		t.Errorf("one more than that: %+v", no)
	}
	if yes := s.confirm(preview, "["+strings.Join(chosen[1:], ",")+"]", 200); len(yes.Items) != 50 || yes.NoCopyLeft != 50 {
		t.Errorf("%d items", len(yes.Items))
	}
}

// More than one part of a backup is one backup, and all of it comes first.
func TestAccountCleanupLargeBackup(t *testing.T) {
	b, ctx, o, _ := backupFixture(t)
	o.Rows = nil
	for i := range debrid.CleanupChoiceMax + 1 {
		o.Rows = append(o.Rows, debrid.ObservedItem{Kind: debrid.ObservedTorrent, ID: fmt.Sprint(i + 1), Hash: cleanupHash(i), State: debrid.ObservedFinished})
	}
	id, err := b.BeforeDelete(ctx, *o, o.Rows[:debrid.CleanupChoiceMax])
	if err != nil {
		t.Fatal(err)
	}
	data, err := b.Download(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := decodeAccount(data); err != nil || len(rows) != debrid.CleanupChoiceMax {
		t.Fatal(len(rows), err)
	}
	if _, err := b.BeforeDelete(ctx, *o, o.Rows); err == nil {
		t.Error("backed up more than a confirmation covers")
	}
}

// Every reason has words, and an unknown one is shown as it is.
func TestAccountCleanupWords(t *testing.T) {
	source, err := os.ReadFile("../debrid/cleanup_membership.go")
	if err != nil {
		t.Fatal(err)
	}
	codes := regexp.MustCompile(`Cleanup[A-Za-z]+ +CleanupReason = "([a-z_]+)"`).FindAllStringSubmatch(string(source), -1)
	if len(codes) != len(cleanupWords) {
		t.Errorf("%d reasons, words for %d", len(codes), len(cleanupWords))
	}
	for _, code := range codes {
		if cleanupWords[debrid.CleanupReason(code[1])] == "" {
			t.Errorf("no words for %s", code[1])
		}
	}
	for titles, want := range map[int]string{0: "", 1: "1 title has no name yet; what belongs to it can only be told by its hash", 3: "3 titles have no name yet; what belongs to them can only be told by its hash"} {
		if got := namelessNote(titles); got != want {
			t.Errorf("%d: %q", titles, got)
		}
	}
	for titles, want := range map[int]string{0: "", 1: "1 title may have more names than are known yet; what belongs to it under another one can only be told by its hash", 3: "3 titles may have more names than are known yet; what belongs to them under another one can only be told by its hash"} {
		if got := partlyNamedNote(titles); got != want {
			t.Errorf("%d: %q", titles, got)
		}
	}
	// Of one that may go as the last nobody is told that another copy stays.
	for _, ask := range []debrid.CleanupAsk{debrid.CleanupAskRemove, debrid.CleanupAskSpare, debrid.CleanupAskLast} {
		for _, stays := range []bool{false, true} {
			if got := copyTold(ask, stays); (got == nil) != (stays && ask == debrid.CleanupAskLast) || got != nil && *got != stays {
				t.Errorf("%s, stays %t: %v", ask, stays, got)
			}
		}
	}
	const end = " They are backed up first. Each is looked at once more before it goes, now also by the names of its files, and stays if anything can need it."
	for want, got := range map[string]string{
		"1 item will be deleted from Home. 1 item may be the last copy there.":                                                                         confirmMessage("Home", 1, 0, 0, 1, 0, 0, debrid.CleanupUnnamed{}),
		"4 items will be deleted from Home. 1 torrent will have no copy left there. 2 items may be the last copy there. Of 1 item another copy stays.": confirmMessage("Home", 4, 1, 1, 2, 0, 0, debrid.CleanupUnnamed{}),
	} {
		if got != want+end {
			t.Errorf("%q, want %q", got, want+end)
		}
	}
	if got := cleanupWhy([]debrid.CleanupReason{"new", debrid.CleanupPinned}); got != "new; a pin names it" {
		t.Error(got)
	}
}

// What stops the whole clean-up says so in words, before the preview and in the middle.
func TestAccountCleanupStoppedBy(t *testing.T) {
	importing := &debrid.CleanupImportError{Imports: []debrid.ImportUnderWay{{Name: "Films", State: "ready"}}}
	for name, tc := range map[string]struct {
		err         error
		status      int
		code, words string
	}{
		"an import":         {importing, 409, "import_under_way", `The one from "Films" waits to be confirmed or stopped.`},
		"slow records":      {debrid.ErrCleanupSlow, 503, "too_slow", "could not read them in time"},
		"an account in use": {fmt.Errorf("%w: %w", debrid.ErrCleanupUnavailable, core.ErrWaitingForSlot), 503, "account_busy", "Try again shortly"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newCleanupServer(t, cleanupHash(0), cleanupHash(1))
			s.on()
			var now error
			free := s.care.Cleanup.Sources.Kept
			s.care.Cleanup.Sources.Kept = func(ctx context.Context, reading uint64, items []debrid.KeptItem) (debrid.KeptNames, error) {
				s.mu.Lock()
				defer s.mu.Unlock()
				if now != nil {
					return debrid.KeptNames{}, now
				}
				return free(ctx, reading, items)
			}
			set := func(err error) { s.mu.Lock(); now = err; s.mu.Unlock() }
			set(tc.err)
			status, _, data := s.send("owner", "POST", "/debrid/cleanup/preview", `{"account":"box"}`)
			var out struct {
				Error struct{ Code, Message string }
			}
			if err := json.Unmarshal(data, &out); err != nil || status != tc.status || out.Error.Code != tc.code || !strings.Contains(out.Error.Message, tc.words) {
				t.Fatalf("%d %s %v", status, data, err)
			}
			if tc.status == 503 && tc.code == "account_busy" {
				return // it passes, and a clean-up under way waits for it
			}
			set(nil)
			yes := s.confirm(s.preview().ID, `[{"index":0,"ask":"remove"},{"index":1,"ask":"remove"}]`, 200)
			set(tc.err)
			s.read("POST", "/debrid/cleanup", `{"token":"`+yes.Token+`"}`, 202, nil)
			if got := s.ended(); got.State != "failed" || got.Error == nil || got.Error.Code != tc.code || !strings.Contains(got.Error.Message, tc.words) || len(s.deleted()) != 0 {
				t.Errorf("%+v, deleted %v", got, s.deleted())
			}
		})
	}
}

// An entry about a removed torrent is for the owner alone, as a restore's is.
func TestAccountCleanupLogPrivate(t *testing.T) {
	log := auditlog.NewStore(store.OpenTest(t))
	defer log.Close()
	if err := log.Add(t.Context(), auditlog.Entry{Category: "provider", Action: auditlog.AccountCleanupAction, Label: "Removed", Target: "secret name", Details: []byte(`{"hash":"abc","account":"Home","outcome":"removed"}`)}); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []bool{true, false} {
		for q, found := range map[string]bool{"": true, "secret": owner, "abc": owner} {
			page, err := log.List(t.Context(), auditlog.Query{Q: q, Owner: owner})
			if err != nil || (len(page.Entries) == 1) != found {
				t.Fatalf("owner %t looks for %q: %+v %v", owner, q, page.Entries, err)
			}
			if found && (page.Entries[0].Target != "") != owner {
				t.Errorf("owner %t reads %+v", owner, page.Entries[0])
			}
		}
	}
}

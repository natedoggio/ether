package admin_test

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// catalogued stores titles in the catalogue, where the list's index reads
// the names, and gives them to the page's own name lookup.
func (f *keptFixture) catalogued(titles ...core.Title) {
	f.t.Helper()
	if f.names == nil {
		f.names = map[core.RatingKey]*core.Title{}
	}
	for _, title := range titles {
		f.names[title.Key] = &title
		if title.Type == "" {
			title.Type = core.TypeMovie
		}
		if _, err := f.db.ExecContext(f.t.Context(), `INSERT INTO catalog_titles(key,type,title,year,show_title,season,episode) VALUES(?,?,?,?,?,?,?)`,
			title.Key, title.Type, title.Title, title.Year, title.ShowTitle, title.Season, title.Episode); err != nil {
			f.t.Fatal(err)
		}
	}
}

// indexed runs the Ready record, as a server does, until it has read
// everything once and so built the list.
func (f *keptFixture) indexed() {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), `UPDATE keep_list_reads SET done=0`); err != nil {
		f.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(f.t.Context())
	done := make(chan struct{})
	go func() {
		(&keep.Mirror{Configured: f.svc.Configured}).Run(ctx, f.st, nil, nil)
		close(done)
	}()
	defer func() { stop(); <-done }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		r := req("GET", "/ether/api/kept?page=1", "")
		r.Header.Set("Authorization", "Bearer owner")
		if res := serve(f.h, r); res.Code == 200 {
			return
		} else if time.Now().After(deadline) {
			f.t.Fatalf("the list was not built: %d %s", res.Code, res.Body)
		}
	}
}

func keptKeys(page map[string]any) (out []string) {
	for _, k := range page["keeps"].([]any) {
		out = append(out, k.(map[string]any)["key"].(string))
	}
	return out
}

func keptFirst(page map[string]any) map[string]any {
	return page["keeps"].([]any)[0].(map[string]any)["titles"].([]any)[0].(map[string]any)
}

// A page has its place, the totals, the counts of every status and the
// frozen accounts, beside what the older list returns.
func TestKeptListPage(t *testing.T) {
	f := newKeptFixture(t)
	f.catalogued(core.Title{Key: f.film, Title: "Harbour", Year: 2021}, core.Title{Key: f.waiting, Title: "Anchor", Year: 2020},
		core.Title{Key: f.episode, Type: core.TypeEpisode, Title: "Lamp", ShowTitle: "Coast", Season: 1, Episode: 2})
	if got := f.call(f.read, "GET", "?sort=title", 503); keptCode(got) != "keep_upgrading" {
		t.Fatal(got)
	}
	f.call(f.read, "GET", "", 200) // the older list does not wait for it
	f.indexed()
	film, waiting, episode := f.film.String(), f.waiting.String(), f.episode.String()
	page := f.call(f.read, "GET", "?page=1&limit=2&sort=title", 200)
	if page["page"] != 1.0 || page["limit"] != 2.0 || page["total"] != 3.0 || page["next"] != nil || !slices.Equal(keptKeys(page), []string{waiting, episode}) {
		t.Fatal(page)
	}
	counts, frozen := page["counts"].(map[string]any), page["frozen"].([]any)
	sum := 0.0
	for _, status := range []string{"problem", "downloading", "looking", "waiting", "ready"} {
		n, ok := counts[status].(float64)
		if !ok {
			t.Fatalf("no count of %s: %v", status, counts)
		}
		sum += n
	}
	if sum != 3 || counts["warning"] != 0.0 || len(counts) != 6 || len(frozen) != 0 {
		t.Fatal(counts, frozen)
	}
	if got := keptKeys(f.call(f.read, "GET", "?page=2&limit=2&sort=title", 200)); !slices.Equal(got, []string{film}) {
		t.Fatal(got)
	}
	for query, want := range map[string][]string{
		"?q=lamp": {episode}, "?q=coast": {episode}, "?q=2020": {waiting}, "?q=film.2021": {film}, "?q=nothing": nil,
		"?page=1": {film, waiting, episode}, "?sort=kept&dir=asc": {film, waiting, episode}, "?sort=title&dir=desc": {film, episode, waiting},
	} {
		if got := keptKeys(f.call(f.read, "GET", query, 200)); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", query, got, want)
		}
	}
	if !page["enabled"].(bool) {
		t.Fatal("the list does not say that Keep is on")
	}
	one := f.call(f.read, "GET", "/"+episode, 200)
	if entry := one["keeps"].([]any)[0].(map[string]any); entry["kind"] != "episode" || entry["createdAt"] == nil || one["enabled"] != true || len(one) != 3 {
		t.Fatal(one)
	}
}

// The status filter lists exactly the rows that show that status, and the
// counts are what the filters list, whatever the state.
func TestKeptListStatus(t *testing.T) {
	f := newKeptFixture(t)
	seeds := seedKeptStates(t, t.Context(), f)
	f.indexed()
	want, total := map[string][]string{}, 0
	for _, k := range f.call(f.read, "GET", "?limit=100", 200)["keeps"].([]any) {
		entry := k.(map[string]any)
		status := entry["titles"].([]any)[0].(map[string]any)["status"].(string)
		want[status] = append(want[status], entry["key"].(string))
		total++
	}
	if total != len(seeds)+3 {
		t.Fatalf("%d titles", total)
	}
	for _, status := range []string{"ready", "downloading", "looking", "waiting", "problem"} {
		if len(want[status]) == 0 {
			t.Errorf("no title is %s", status)
		}
		page := f.call(f.read, "GET", "?limit=100&status="+status, 200)
		if got := keptKeys(page); !slices.Equal(got, want[status]) || page["total"] != float64(len(want[status])) || page["counts"].(map[string]any)[status] != page["total"] {
			t.Errorf("%s: %v of %v, counts %v; want %v", status, got, page["total"], page["counts"], want[status])
		}
	}
	// warning=1 lists what attention=1 does, and each row says why and since when.
	attention := keptKeys(f.call(f.read, "GET", "?limit=100&attention=1", 200))
	page := f.call(f.read, "GET", "?limit=100&warning=1", 200)
	got := keptKeys(page)
	if len(got) == 0 || !slices.Equal(got, attention) || page["counts"].(map[string]any)["warning"] != float64(len(got)) {
		t.Errorf("warning=1 lists %v, attention=1 %v", got, attention)
	}
	codes := []string{"nothing-added", "account-full-or-paused", "select-files", "open-failed", "removed-repeatedly", "gone-from-account", "renumbered"}
	for _, k := range page["keeps"].([]any) {
		w, _ := k.(map[string]any)["titles"].([]any)[0].(map[string]any)["warning"].(map[string]any)
		by, blocked := w["blockedBy"].(map[string]any)
		if want := w["code"] == "renumbered"; blocked != want || want && (by["key"] != core.EpisodeKey(7, 2, 5).String() || by["season"] != 2.0 || by["episode"] != 5.0) {
			t.Errorf("a warning %v", w)
		}
		if picked, there := w["picked"].(map[string]any); there != blocked || there && (picked["name"] != "Another.Release.2020.1080p-GRP" || len(picked) != 1) {
			t.Errorf("of what was picked a warning says %v", w)
		}
		if code, _ := w["code"].(string); !slices.Contains(codes, code) || w["at"] == nil {
			t.Errorf("%v warns %v", k.(map[string]any)["key"], w)
		}
	}
}

// What the list refuses; the older parameters go on as they were and do not
// mix with the new ones.
func TestKeptListInput(t *testing.T) {
	f := newKeptFixture(t)
	f.indexed()
	for _, query := range []string{"?page=0", "?page=x", "?page=", "?page=100001", "?sort=", "?sort=added", "?sort=Title", "?dir=up", "?dir=", "?status=", "?status=not-held", "?status=Ready",
		"?warning=0", "?warning=", "?q=a&q=b", "?sort=title&sort=title", "?q=" + strings.Repeat("a", 101), "?q=%ff", "?page=1&limit=0", "?q=a&limit=101",
		"?page=1&after=1", "?attention=1&q=a", "?attention=1&warning=1", "?sort=title&after=1:2",
		"/" + f.film.String() + "?q=a", "/" + f.film.String() + "?page=1", "/" + f.film.String() + "?warning=1"} {
		if got := f.call("owner", "GET", query, 400); keptCode(got) != "invalid_request" {
			t.Fatalf("%s: %v", query, got)
		}
	}
	f.call(f.viewer, "GET", "?page=1", 401)
	f.call("", "GET", "?q=a", 401)
	f.call(f.read, "HEAD", "?q=a&sort=title&status=ready", 200)
	// A blank search and the default order are the whole list.
	if got := f.call(f.read, "GET", "?"+url.Values{"q": {"  "}, "limit": {"100"}}.Encode(), 200); got["total"] != 3.0 {
		t.Fatal(got)
	}
	page := f.call(f.read, "GET", "?limit=2", 200)
	if page["next"] == nil || page["total"] != nil || page["counts"] != nil {
		t.Fatal(page)
	}
}

// Everyone who reads the list learns which service is frozen and since
// when, and how many copies are missing or failed; only who manages accounts
// learns which account, and what names its set.
func TestKeptListFrozen(t *testing.T) {
	f := newKeptFixture(t)
	f.indexed()
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('acct-fp-1',?),('acct-fp-2',?)`, 1_800_000_000_000, 1_800_000_060_000); err != nil {
		t.Fatal(err)
	}
	hold := func() int64 {
		var id int64
		if err := f.db.QueryRowContext(t.Context(), `SELECT hold_id FROM keep_routes WHERE account_fp='acct-fp-1'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	if err := f.st.PutRoute(t.Context(), keep.Route{HoldID: hold(), ProviderID: "deb-2", AccountFP: "acct-fp-2", ItemID: "item-secret-3", Origin: keep.OriginMatched, Status: keep.RoutePresent, Selection: keep.Selection{All: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `UPDATE keep_routes SET next_due=1,first_miss_at=CASE WHEN account_fp='acct-fp-1' THEN 2 END,first_failed_at=CASE WHEN account_fp='acct-fp-2' THEN seen_at+1 END`); err != nil {
		t.Fatal(err)
	}
	missing, failed := 1.0, 1.0
	at1, at2 := time.UnixMilli(1_800_000_000_000).UTC().Format(time.RFC3339), time.UnixMilli(1_800_000_060_000).UTC().Format(time.RFC3339)
	for token, want := range map[string][]any{
		f.read:   {map[string]any{"service": "Real-Debrid", "at": at1, "missing": missing, "failed": 0.0}, map[string]any{"service": "TorBox", "at": at2, "missing": 0.0, "failed": failed}},
		f.manage: {map[string]any{"service": "Real-Debrid", "at": at1, "missing": missing, "failed": 0.0, "account": "deb-1", "name": "Home"}, map[string]any{"service": "TorBox", "at": at2, "missing": 0.0, "failed": failed, "account": "deb-2"}},
	} {
		got, sets := f.call(token, "GET", "?page=1", 200)["frozen"].([]any), map[any]bool{}
		for _, a := range got {
			at, err := time.Parse(time.RFC3339Nano, a.(map[string]any)["at"].(string))
			if err != nil {
				t.Fatal(err)
			}
			a.(map[string]any)["at"] = at.UTC().Format(time.RFC3339)
			if set := a.(map[string]any)["set"]; set != nil && set != "" {
				sets[set] = true
			}
			delete(a.(map[string]any), "set")
		}
		if len(sets) != map[string]int{f.manage: 2}[token] {
			t.Errorf("sets %v", sets)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%v, want %v", got, want)
		}
	}
	if raw := fmt.Sprint(f.call("owner", "GET", "?page=1", 200)); strings.Contains(raw, "acct-fp") {
		t.Fatal("an account fingerprint is shown")
	}
}

// The owner alone confirms what a frozen account has lost, by the set that the
// list showed. A set that is no longer the present one changes nothing.
func TestKeptConfirmLoss(t *testing.T) {
	f := newKeptFixture(t)
	f.indexed()
	for _, q := range []string{
		`INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('acct-fp-1',7)`,
		`UPDATE keep_routes SET next_due=1,seen_at=1,first_failed_at=2 WHERE account_fp='acct-fp-1'`,
	} {
		if _, err := f.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	set := f.call("owner", "GET", "?page=1", 200)["frozen"].([]any)[0].(map[string]any)["set"].(string)
	body := func(account, set string) string {
		return fmt.Sprintf(`{"account":%q,"set":%q}`, account, set)
	}
	const path = "/confirm-loss"
	for _, tc := range []struct {
		token, body string
		status      int
		code        string
	}{
		{f.manage, body("deb-1", set), 403, "owner_required"},
		{f.read, `{`, 403, "admins_forbidden"},
		{"owner", `{`, 400, "invalid_request"},
		{"owner", body("deb-1", ""), 400, "invalid_request"},
		{"owner", body("deb-1", "another"), 409, "changed"},
		{"owner", body("deb-2", set), 409, "changed"},
		{"owner", body("deb-9", set), 409, "changed"},
	} {
		if got := f.callBody(tc.token, "POST", path, tc.body, tc.status); keptCode(got) != tc.code {
			t.Errorf("%s: %v", tc.body, got)
		}
	}
	state := func() (failed, frozen int) {
		if err := f.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM keep_routes WHERE status='failed'),(SELECT COUNT(*) FROM keep_account_freezes)`).Scan(&failed, &frozen); err != nil {
			t.Fatal(err)
		}
		return
	}
	if failed, frozen := state(); failed != 0 || frozen != 1 {
		t.Fatalf("refused, and %d are failed, %d frozen", failed, frozen)
	}
	if got := f.callBody("owner", "POST", path, body("deb-1", set), 200); got["confirmed"] != true {
		t.Fatal(got)
	}
	if failed, frozen := state(); failed != 1 || frozen != 0 {
		t.Fatalf("confirmed, and %d are failed, %d frozen", failed, frozen)
	}
	if got := f.callBody("owner", "POST", path, body("deb-1", set), 409); keptCode(got) != "changed" {
		t.Fatal(got)
	}
}

// The file's facts are the release name's until a probe has measured the
// very file; the list has the short form.
func TestKeptMedia(t *testing.T) {
	f := newKeptFixture(t)
	f.indexed()
	media := func(path string) map[string]any {
		t.Helper()
		m, _ := keptFirst(f.call(f.read, "GET", path, 200))["media"].(map[string]any)
		return m
	}
	if m := media("?limit=1&sort=kept"); m["height"] != 1080.0 || m["measured"] != nil {
		t.Fatal(m)
	}
	info := core.MediaInfo{BitrateKbps: 8000, FileSize: 9, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 1600, ColorTransfer: "smpte2084"},
		{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true},
		{Index: 2, Type: "audio", Codec: "aac", Channels: 2, Language: "fra"},
		{Index: 3, Type: "subtitle", Codec: "subrip", Language: "eng"}}}
	var fail error
	f.svc.Tracks = func(_ context.Context, targets []vault.TrackTarget) (map[vault.TrackTarget]core.MediaInfo, error) {
		out := map[vault.TrackTarget]core.MediaInfo{}
		for _, target := range targets {
			if target.Key == vault.TorrentKey(keptHash) {
				out[target] = info
			}
		}
		return out, fail
	}
	short := media("?limit=1&sort=kept")
	if want := (map[string]any{"height": 2160.0, "hdr10": true, "dolbyVision": false, "measured": true}); !maps.Equal(short, want) {
		t.Fatalf("%v, want %v", short, want)
	}
	full := media("/" + f.film.String() + "?details=1")
	if full["videoCodec"] != "hevc" || full["audioCodec"] != "eac3" || full["channels"] != "5.1" || full["bitrate"] != 8_000_000.0 || full["atmos"] != false ||
		fmt.Sprint(full["audioLanguages"], full["subtitleLanguages"]) != "[en fr] [en]" {
		t.Fatal(full)
	}
	info.FileSize = 10 // another file of the release
	if m := media("?limit=1&sort=kept"); m["height"] != 1080.0 || m["measured"] != nil {
		t.Fatal(m)
	}
	info.FileSize, fail = 9, context.DeadlineExceeded
	if m := media("?limit=1&sort=kept"); m["height"] != 1080.0 {
		t.Fatal(m)
	}
}

// The probe of an episode is stored under the episode its release names, or
// under the release when that names no single one: then it counts only when
// it is known to be of the kept file.
func TestKeptMediaOfEpisode(t *testing.T) {
	f := newKeptFixture(t)
	ctx := t.Context()
	hash := strings.Repeat("ab", 20)
	f.catalogued(core.Title{Key: f.episode, Type: core.TypeEpisode, Title: "Lamp", ShowTitle: "Coast", Season: 1, Episode: 2})
	hold, err := f.st.PutHold(ctx, keep.Hold{ReleaseID: "rel-ep", Name: "Coast.Collection.720p.HDTV", Size: 90, Protocol: "torrent", ContentKey: hash})
	if err != nil {
		t.Fatal(err)
	}
	keeps, err := f.svc.Title(ctx, keep.Principal{Owner: true}, f.episode, keep.Evidence{})
	if err != nil {
		t.Fatal(err)
	}
	b := keeps.Keeps[0].Rows[0].Binding
	b.HoldID, b.BoundBy, b.FilePath, b.FileSize, b.ReleaseID = hold.ID, keep.BoundByMatch, "e2.mkv", 30, "rel-ep"
	if err := f.st.Bind(ctx, b); err != nil {
		t.Fatal(err)
	}
	stored := map[vault.TrackTarget]core.MediaInfo{}
	f.svc.Tracks = func(_ context.Context, targets []vault.TrackTarget) (map[vault.TrackTarget]core.MediaInfo, error) {
		out := map[vault.TrackTarget]core.MediaInfo{}
		for _, target := range targets {
			if info, ok := stored[target]; ok {
				out[target] = info
			}
		}
		return out, nil
	}
	probe := func(size int64) core.MediaInfo {
		return core.MediaInfo{FileSize: size, Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 1920, Height: 1080}}}
	}
	key := vault.TorrentKey(hash)
	for _, tc := range []struct {
		name     string
		target   vault.TrackTarget
		size     int64
		measured bool
	}{
		{"its episode", vault.TrackTarget{Key: key, Season: 1, Episode: 2}, 30, true},
		{"its episode, size not known", vault.TrackTarget{Key: key, Season: 1, Episode: 2}, 0, true},
		{"another episode", vault.TrackTarget{Key: key, Season: 1, Episode: 3}, 30, false},
		{"the release, this file", vault.TrackTarget{Key: key}, 30, true},
		{"the release, another file", vault.TrackTarget{Key: key}, 31, false},
		{"the release, size not known", vault.TrackTarget{Key: key}, 0, false},
	} {
		clear(stored)
		stored[tc.target] = probe(tc.size)
		m := keptFirst(f.call(f.read, "GET", "/"+f.episode.String(), 200))["media"].(map[string]any)
		if (m["measured"] == true) != tc.measured || (m["height"] == 1080.0) != tc.measured {
			t.Errorf("%s: %v", tc.name, m)
		}
	}
}

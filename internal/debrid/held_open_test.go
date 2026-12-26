package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	heldPath = "Show/Show.S01E01.mkv"
	heldSize = int64(1000)
)

// heldFileSpec is one file of a scripted item. id is rendered per kind (an
// integer, a link, or "f"+id); percent is Debrid-Link's raw progress.
type heldFileSpec struct {
	id, path string
	size     int64
	selected bool
	zipped   bool
	percent  string
}

// heldItemSpec is a scripted item: what the provider answers about it.
type heldItemSpec struct {
	id, hash, state string // state: ready, downloading, await
	files           []heldFileSpec
	linkSize        int64  // the size a link answer reports (0: none)
	linkFails       bool   // the link request fails
	expires         string // Torrin's signed URL expiry (unix seconds)
	zip, maint      bool   // Debrid-Link's isZip and srvMaint
	rowPercent      string // Debrid-Link's row progress
	rowStatus       int    // Debrid-Link's row status
	// unlinkedTwin adds, after the recorded file, a second entry with its
	// path and size and no link; unlinked drops the recorded file's link
	// (AllDebrid, Torrin). omitID drops its id (Real-Debrid). others puts
	// another item in the answer before this one (Debrid-Link).
	// unreadable adds a file entry AllDebrid's walk cannot decode.
	unlinkedTwin, unlinked, omitID, others, unreadable bool
}

// heldScenario shapes the item for a scenario. Every scenario starts from a
// finished item holding the recorded file (id 1) and a second, selected file.
func heldScenario(sc string) heldItemSpec {
	it := heldItemSpec{id: "7", hash: strings.ToUpper(testHash), state: "ready", expires: "1798000000", rowPercent: "100", rowStatus: 100, linkSize: heldSize,
		files: []heldFileSpec{{"1", heldPath, heldSize, true, false, "100"}, {"2", "Show/extra.mkv", 5, true, false, "100"}}}
	switch sc {
	case "other hash":
		it.hash = strings.Repeat("cd", 20)
	case "other id":
		it.id = "8"
	case "file not in item":
		it.files[0].path = "Show/Show.S01E02.mkv"
	case "size differs":
		it.files[0].size = heldSize + 1
	case "file size zero":
		it.files[0].size = 0
	case "downloading":
		it.state, it.rowStatus, it.rowPercent = "downloading", 4, "35"
		it.files[0].percent = "35"
	case "selection differs":
		it.files[0].selected = false
	case "awaiting selection":
		it.state = "await"
	case "link fails":
		it.linkFails = true
	case "link size differs":
		it.linkSize = 2 * heldSize
	case "link size unknown":
		it.linkSize = 0
	case "unlinked twin":
		it.unlinkedTwin = true
	case "unlinked file":
		it.unlinked = true
	case "file id written another way":
		// The second file's id is the recorded one's, spelled otherwise.
		it.files[1].id = "1.0"
	case "recorded file id written another way":
		it.files[0].id = "1.0"
	case "zero file id":
		it.files[0].id = "0"
	case "millisecond link expiry":
		it.expires = "1798000000000"
	case "omitted file id":
		it.omitID = true
	case "unreadable file entry":
		it.unreadable = true
	case "answer carries other items":
		it.others = true
	case "later selected file":
		// An unselected entry and another selected file come first.
		it.files = []heldFileSpec{{"3", "Show/a.mkv", 7, true, false, "100"}, {"2", "Show/b.mkv", 8, false, false, "100"}, {"1", heldPath, heldSize, true, false, "100"}}
	case "duplicate file ids":
		// Two files share id 1; the recorded one is the second.
		it.files = []heldFileSpec{{"1", "Show/Show.S01E02.mkv", heldSize, true, false, "100"}, {"1", heldPath, heldSize, true, false, "100"}}
	case "duplicate path":
		it.files = append(it.files, heldFileSpec{"3", heldPath, heldSize, true, false, "100"})
	case "case twin":
		it.files = append(it.files, heldFileSpec{"3", strings.ToLower(heldPath), heldSize, true, false, "100"})
	case "release targets another file", "release targets another episode", "episode target in a pack", "episode target in a pack, other episode recorded":
		// The item holds E01 and E02; the recording names E02.
		it.files = []heldFileSpec{{"1", heldPath, heldSize, true, false, "100"}, {"2", "Show/Show.S01E02.mkv", heldSize, true, false, "100"}}
	case "ambiguous pack":
		it.files = append(it.files, heldFileSpec{"3", "Other/Show.S01E01.mkv", heldSize, true, false, "100"})
	case "zipped":
		it.files[0].zipped = true
	case "zip":
		it.zip = true
	case "maintenance":
		it.maint = true
	case "partial file":
		it.files[0].percent = "50"
	case "progress 100.0":
		it.rowStatus, it.rowPercent = 4, "100.0"
		it.files[0].percent = "100.0"
	case "expired link":
		it.expires = fmt.Sprint(obsTime.Add(-time.Hour).Unix())
	case "link inside the refresh margin":
		it.expires = fmt.Sprint(obsTime.Add(linkMargin / 2).Unix())
	}
	return it
}

// heldFixture is one kind: the scripted answers for an item, and the exact
// requests (method, path, query and body, credentials left out) an open of
// item 7's file 1 may send, each at most once.
type heldFixture struct {
	kind    string
	allowed map[string]bool
	answers func(it heldItemSpec, scenario string) map[string]lookupAnswer
	// skip names the scenarios that do not apply to the kind, and why.
	skip map[string]string
}

const (
	heldSkipSelect = "only Real-Debrid selects files on an item"
	heldSkipLink   = "the link comes with the item read: no link request"
	heldSkipSize   = "the link answer carries no size"
	heldSkipIDs    = "a file's id is its name: duplicate ids are duplicate paths"
)

func heldStatus(sc string, path string, a lookupAnswer) map[string]lookupAnswer {
	switch sc {
	case "provider error":
		return map[string]lookupAnswer{path: {500, `{}`}}
	case "auth":
		return map[string]lookupAnswer{path: {401, `{}`}}
	case "throttled":
		return map[string]lookupAnswer{path: {429, `{}`}}
	}
	return map[string]lookupAnswer{path: a}
}

func heldFixtures() []heldFixture {
	only := func(reason string, scenarios ...string) map[string]string {
		out := map[string]string{}
		for _, sc := range scenarios {
			out[sc] = reason
		}
		return out
	}
	merge := func(ms ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range ms {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	notRD := only(heldSkipSelect, "selection differs", "awaiting selection")
	notTB := only("only TorBox marks a file zipped", "zipped")
	notDL := only("only Debrid-Link reports these", "zip", "maintenance", "partial file", "progress 100.0")
	notTorrin := only("only Torrin's links carry their own expiry", "expired link", "link inside the refresh margin", "millisecond link expiry")
	numeric := only("file ids are not JSON numbers here", "file id written another way", "recorded file id written another way")
	notTBOnly := only("only TorBox numbers files from zero", "zero file id")
	// Real-Debrid, TorBox and Debrid-Link list every file with its id: a
	// second entry with the recorded path is the duplicate path row.
	notUnlinked := only("only AllDebrid and Torrin list a file without its link", "unlinked twin", "unlinked file")
	notRDOnly := only("only Real-Debrid numbers its files", "omitted file id")
	notADOnly := only("only AllDebrid's file tree is walked", "unreadable file entry")
	notDLOnly := only("only Debrid-Link answers may list more than the asked id", "answer carries other items")
	return []heldFixture{
		{config.DebridRealDebrid, map[string]bool{"GET /torrents/info/7": true, "POST /unrestrict/link link=https%3A%2F%2Frd.invalid%2Fd%2F1": true}, func(it heldItemSpec, sc string) map[string]lookupAnswer {
			if sc == "gone" {
				return map[string]lookupAnswer{"GET /torrents/info/7": {404, `{"error":"unknown_ressource","error_code":7}`}}
			}
			status := "downloaded"
			switch it.state {
			case "downloading":
				status = "downloading"
			case "await":
				status = "waiting_files_selection"
			}
			var files, links []string
			for _, f := range it.files {
				sel := 0
				if f.selected && it.state != "await" {
					sel = 1
					links = append(links, fmt.Sprintf("%q", "https://rd.invalid/d/"+f.id))
				}
				id := `"id":` + f.id + `,`
				if it.omitID && f.path == heldPath {
					id = ""
				}
				files = append(files, fmt.Sprintf(`{%s"path":"/%s","bytes":%d,"selected":%d}`, id, f.path, f.size, sel))
			}
			info := fmt.Sprintf(`{"id":%q,"hash":%q,"status":%q,"files":[%s],"links":[%s]}`, it.id, it.hash, status, strings.Join(files, ","), strings.Join(links, ","))
			out := heldStatus(sc, "GET /torrents/info/7", lookupAnswer{200, info})
			out["POST /unrestrict/link"] = lookupAnswer{200, fmt.Sprintf(`{"download":"https://cdn.rd.invalid/f","filesize":%d}`, it.linkSize)}
			if it.linkFails {
				out["POST /unrestrict/link"] = lookupAnswer{503, `{}`}
			}
			return out
		}, merge(notTB, notDL, notTorrin, notUnlinked, notDLOnly, notADOnly, notTBOnly)},
		{config.DebridAllDebrid, map[string]bool{"GET /v4.1/magnet/status id=7": true, "POST /v4/magnet/files id%5B%5D=7": true, "POST /v4/link/unlock link=https%3A%2F%2Fad.invalid%2Fl%2F1": true}, func(it heldItemSpec, sc string) map[string]lookupAnswer {
			if sc == "gone" {
				return map[string]lookupAnswer{"GET /v4.1/magnet/status": {200, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`}}
			}
			code := 4
			if it.state == "downloading" {
				code = 1
			}
			var files []string
			for _, f := range it.files {
				dir, name, _ := strings.Cut(f.path, "/")
				link := "https://ad.invalid/l/" + f.id
				if it.unlinked && f.path == heldPath {
					link = ""
				}
				files = append(files, fmt.Sprintf(`{"n":%q,"e":[{"n":%q,"s":%d,"l":%q}]}`, dir, name, f.size, link))
				if it.unlinkedTwin && f.path == heldPath {
					files = append(files, fmt.Sprintf(`{"n":%q,"e":[{"n":%q,"s":%d}]}`, dir, name, f.size))
				}
			}
			if it.unreadable {
				files = append(files, `"x"`)
			}
			out := heldStatus(sc, "GET /v4.1/magnet/status", lookupAnswer{200, fmt.Sprintf(`{"status":"success","data":{"magnets":{"id":%s,"hash":%q,"statusCode":%d}}}`, it.id, it.hash, code)})
			out["POST /v4/magnet/files"] = lookupAnswer{200, fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":%q,"hash":%q,"files":[%s]}]}}`, it.id, it.hash, strings.Join(files, ","))}
			out["POST /v4/link/unlock"] = lookupAnswer{200, fmt.Sprintf(`{"status":"success","data":{"link":"https://cdn.ad.invalid/f","filesize":%d}}`, it.linkSize)}
			if it.linkFails {
				out["POST /v4/link/unlock"] = lookupAnswer{500, `{}`}
			}
			return out
		}, merge(notRD, notTB, notDL, notTorrin, notRDOnly, notDLOnly, numeric, notTBOnly)},
		{config.DebridTorBox, map[string]bool{"GET /torrents/mylist bypass_cache=true&id=7": true, "GET /torrents/requestdl file_id=1&torrent_id=7&zip_link=false": true, "GET /torrents/requestdl file_id=0&torrent_id=7&zip_link=false": true}, func(it heldItemSpec, sc string) map[string]lookupAnswer {
			if sc == "gone" {
				return map[string]lookupAnswer{"GET /torrents/mylist": {404, `{"success":false,"error":"ITEM_NOT_FOUND","detail":"x"}`}}
			}
			state, present := "cached", true
			if it.state == "downloading" {
				state, present = "downloading", false
			}
			var files []string
			for _, f := range it.files {
				files = append(files, fmt.Sprintf(`{"id":%s,"name":%q,"size":%d,"zipped":%t}`, f.id, f.path, f.size, f.zipped))
			}
			out := heldStatus(sc, "GET /torrents/mylist", lookupAnswer{200, fmt.Sprintf(`{"success":true,"data":{"id":%s,"hash":%q,"download_state":%q,"download_present":%t,"download_finished":%t,"files":[%s]}}`,
				it.id, it.hash, state, present, present, strings.Join(files, ","))})
			out["GET /torrents/requestdl"] = lookupAnswer{200, `{"success":true,"data":"https://cdn.tb.invalid/f"}`}
			if it.linkFails {
				// No link: requestDL would forget the item here.
				out["GET /torrents/requestdl"] = lookupAnswer{200, `{"success":true,"data":""}`}
			}
			return out
		}, merge(notRD, only(heldSkipSize, "link size differs", "link size unknown"), notDL, notTorrin, notUnlinked, notRDOnly, notDLOnly, notADOnly)},
		{config.DebridDebridLink, map[string]bool{"GET /seedbox/list ids=7": true}, func(it heldItemSpec, sc string) map[string]lookupAnswer {
			if sc == "gone" {
				return map[string]lookupAnswer{"GET /seedbox/list": {200, `{"success":true,"value":[]}`}}
			}
			var files []string
			for _, f := range it.files {
				files = append(files, fmt.Sprintf(`{"id":"f%s","name":%q,"size":%d,"downloadUrl":"https://cdn.dl.invalid/%s","downloadPercent":%s}`, f.id, f.path, f.size, f.id, f.percent))
			}
			others := ""
			if it.others {
				// An answer may list more than the item asked for; only the
				// asked id counts.
				others = fmt.Sprintf(`{"id":"9","hashString":%q,"status":100,"downloadPercent":100,"files":[{"id":"f9","name":%q,"size":%d,"downloadUrl":"https://cdn.dl.invalid/9","downloadPercent":100}]},`,
					strings.Repeat("cd", 20), heldPath, heldSize)
			}
			return heldStatus(sc, "GET /seedbox/list", lookupAnswer{200, fmt.Sprintf(`{"success":true,"value":[%s{"id":%q,"hashString":%q,"status":%d,"downloadPercent":%s,"isZip":%t,"srvMaint":%t,"files":[%s]}]}`,
				others, it.id, it.hash, it.rowStatus, it.rowPercent, it.zip, it.maint, strings.Join(files, ","))})
		}, merge(notRD, only(heldSkipLink, "link fails", "link size differs", "link size unknown"), notTB, notTorrin, notUnlinked, notRDOnly, notADOnly, numeric, notTBOnly)},
		{config.DebridTorrin, map[string]bool{"GET " + torrinJobsPath + "/7": true}, func(it heldItemSpec, sc string) map[string]lookupAnswer {
			if sc == "gone" {
				return map[string]lookupAnswer{"GET " + torrinJobsPath + "/7": {404, `{"error":"job not found"}`}}
			}
			status := "complete"
			if it.state == "downloading" {
				status = "downloading"
			}
			var streams []string
			for _, f := range it.files {
				url := fmt.Sprintf("https://cdn.torrin.invalid/%s?expires=%s", f.id, it.expires)
				if it.unlinked && f.path == heldPath {
					url = ""
				}
				streams = append(streams, fmt.Sprintf(`{"file_name":%q,"size":%d,"signed_url":%q}`, f.path, f.size, url))
				if it.unlinkedTwin && f.path == heldPath {
					streams = append(streams, fmt.Sprintf(`{"file_name":%q,"size":%d}`, f.path, f.size))
				}
			}
			return heldStatus(sc, "GET "+torrinJobsPath+"/7", lookupAnswer{200, fmt.Sprintf(`{"id":%q,"info_hash":%q,"status":%q,"stream_urls":[%s]}`,
				it.id, it.hash, status, strings.Join(streams, ","))})
		}, merge(notRD, only(heldSkipLink, "link fails", "link size differs", "link size unknown"), only(heldSkipIDs, "duplicate file ids"), notTB, notDL, notRDOnly, notDLOnly, notADOnly, numeric, notTBOnly)},
		{config.DebridOffcloud, map[string]bool{"POST /cloud/status " + url.Values{`{"requestId":"7"}`: {""}}.Encode(): true, "GET /cloud/explore/7 format=detailed": true}, func(it heldItemSpec, sc string) map[string]lookupAnswer {
			if sc == "gone" {
				gone := lookupAnswer{404, `{"error":"Transfer not found"}`}
				return map[string]lookupAnswer{"POST /cloud/status": gone, "GET /cloud/explore/7": gone}
			}
			status := "downloaded"
			if it.state == "downloading" {
				status = "downloading"
			}
			var files []string
			for _, f := range it.files {
				link := "https://cdn.oc.invalid/" + f.id
				if it.unlinked && f.path == heldPath {
					link = ""
				}
				files = append(files, fmt.Sprintf(`{"id":"f%s","path":%q,"size":%d,"url":%q}`, f.id, f.path, f.size, link))
				if it.unlinkedTwin && f.path == heldPath {
					files = append(files, fmt.Sprintf(`{"id":"f9","path":%q,"size":%d}`, f.path, f.size))
				}
			}
			out := heldStatus(sc, "POST /cloud/status", lookupAnswer{200, fmt.Sprintf(`{"status":{"requestId":%q,"status":%q}}`, it.id, status)})
			out["GET /cloud/explore/7"] = lookupAnswer{200, "[" + strings.Join(files, ",") + "]"}
			return out
		}, merge(notRD, only(heldSkipLink, "link fails", "link size differs", "link size unknown"), only("its answers about an item name no torrent", "other hash"),
			notTB, notDL, notTorrin, notRDOnly, notDLOnly, notADOnly, numeric, notTBOnly)},
	}
}

// heldOnce allows each request once.
func heldOnce(allowed map[string]bool) map[string]int {
	out := map[string]int{}
	for req, ok := range allowed {
		if ok {
			out[req] = 1
		}
	}
	return out
}

// heldRequest is a request as the allowlists name it: method, path, then
// the query and the form body (sorted), without credentials.
func heldRequest(r *http.Request) string {
	q := r.URL.Query()
	var form url.Values
	if r.Body != nil {
		body, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(body))
	}
	for _, v := range []url.Values{q, form} {
		for _, k := range []string{"token", "agent", "apikey", "api_key", "key"} {
			v.Del(k)
		}
	}
	out := r.Method + " " + r.URL.Path
	if s := q.Encode(); s != "" {
		out += " " + s
	}
	if s := form.Encode(); s != "" {
		out += " " + s
	}
	return out
}

// heldTestService configures kind twice: the recorded account ("id-<kind>")
// answered from answers, whose every request outside allowed, or sent more
// often than allowed says, fails the test, and another account of the same kind ("other-<kind>")
// whose every request fails the test. hook, when set, runs first; when it
// returns true the request fails instead of being answered.
func heldTestService(t *testing.T, kind string, allowed map[string]int, answers map[string]lookupAnswer, hook func(*http.Request) bool) (*Service, *entry, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	var seenMu sync.Mutex
	seen := map[string]int{}
	mk := func(id, key string, answer func(*http.Request) (int, string)) *entry {
		opts := keepReadOptions(answer)
		opts.Now = func() time.Time { return obsTime }
		info, ok := LookupKind(kind)
		if !ok {
			t.Fatalf("kind %q is not registered", kind)
		}
		cfg := config.DebridProvider{Enabled: true, Kind: kind, ID: id, APIKey: key}
		p, err := info.factory(cfg, opts)
		if err != nil {
			t.Fatal(err)
		}
		e := newEntry(cfg, 4)
		e.p = p
		switch p := p.(type) { // as UpdateConfig sets it
		case pacedProvider:
			e.api = p.accountPace()
		case interface{ apiAccount() *accountPacer }:
			e.api = p.apiAccount()
		}
		return e
	}
	e := mk("id-"+kind, testKey, func(r *http.Request) (int, string) {
		requests.Add(1)
		req := heldRequest(r)
		seenMu.Lock()
		seen[req]++
		n := seen[req]
		seenMu.Unlock()
		if n > allowed[req] {
			t.Errorf("%s: request outside the item read and its link, or repeated (%d times): %s", kind, n, req)
			return http.StatusInternalServerError, `{}`
		}
		if hook != nil && hook(r) {
			return http.StatusInternalServerError, `{}`
		}
		a, ok := answers[r.Method+" "+r.URL.Path]
		if !ok {
			return http.StatusInternalServerError, `{}`
		}
		return a.status, a.body
	})
	other := mk("other-"+kind, "other-key-456", func(r *http.Request) (int, string) {
		t.Errorf("%s: request to another account: %s %s", kind, r.Method, r.URL.Path)
		return http.StatusInternalServerError, `{}`
	})
	s := &Service{now: func() time.Time { return obsTime }, known: map[string]knownState{}, payloadMeta: map[string]CachedFileMeta{},
		queued: map[string]queuedDownload{}, queuedByHash: map[string]string{}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s.entries = []*entry{other, e}
	return s, e, requests
}

// heldSeed puts the item in the provider's own caches (lists, known ids,
// recent links) and returns a reading of them: an open must leave them as
// they were, whatever it finds.
func heldSeed(p Provider) func() string {
	seedList := func(c *listCache) {
		c.mu.Lock()
		c.at, c.byHash = obsTime, map[string]string{testHash: "7"}
		c.mu.Unlock()
	}
	readList := func(c *listCache) string {
		c.mu.Lock()
		defer c.mu.Unlock()
		return fmt.Sprint(c.byHash, c.flight != nil)
	}
	readRecent := func(r *recentLinks) string {
		r.mu.Lock()
		defer r.mu.Unlock()
		return fmt.Sprint(r.m)
	}
	switch p := p.(type) {
	case *realDebrid:
		p.list.mu.Lock()
		for _, l := range []*rdList{&p.list.recent, &p.list.full} {
			*l = rdList{at: obsTime, byHash: map[string]string{testHash: "7"}, downloaded: map[string]bool{"7": true}}
		}
		p.list.mu.Unlock()
		return func() string {
			p.list.mu.Lock()
			defer p.list.mu.Unlock()
			return fmt.Sprint(p.list.recent.byHash, p.list.recent.downloaded, p.list.recent.mutations, p.list.full.byHash, p.list.full.downloaded, p.list.full.mutations)
		}
	case *allDebrid:
		seedList(&p.list)
		return func() string { return readList(&p.list) }
	case *torBox:
		seedList(&p.list)
		p.knownMu.Lock()
		p.known = map[string]string{testHash: "7"}
		p.knownMu.Unlock()
		p.recent.put("7", "1", "https://cdn.tb.invalid/recent", obsTime)
		return func() string {
			p.knownMu.Lock()
			known := fmt.Sprint(p.known)
			p.knownMu.Unlock()
			return readList(&p.list) + known + readRecent(&p.recent)
		}
	case *debridLink:
		seedList(&p.list)
		p.knownMu.Lock()
		p.known = map[string]string{testHash: "7"}
		p.knownMu.Unlock()
		p.recent.put("7", "f1", "https://cdn.dl.invalid/recent", obsTime)
		return func() string {
			p.knownMu.Lock()
			known := fmt.Sprint(p.known)
			p.knownMu.Unlock()
			return readList(&p.list) + known + readRecent(&p.recent)
		}
	case *torrin:
		seedList(&p.list)
		return func() string { return readList(&p.list) }
	case *offcloud:
		seedList(&p.list)
		p.recent.put("7", "f1", "https://cdn.oc.invalid/recent", obsTime)
		return func() string { return readList(&p.list) + readRecent(&p.recent) }
	}
	return func() string { return "" }
}

// heldSeedAnswers fills the account's remembered answers, the item's hash
// among them and not last: an open must not change their order.
func heldSeedAnswers(e *entry) {
	if e.api == nil {
		return
	}
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	for _, key := range []answerKey{{hash: strings.Repeat("a1", 20)}, {hash: testHash}, {hash: strings.Repeat("b2", 20)}} {
		e.api.cacheAnswerLocked(key, learnedAnswer{verdict: answerCached, torrentID: "9", expires: obsTime.Add(time.Hour)}, obsTime)
	}
}

func heldRelease() (core.Release, HeldItem) {
	rel := core.Release{ID: "rel-1", Name: "Show.S01E01.1080p", Protocol: core.ProtocolTorrent, InfoHash: testHash,
		Target: &core.ReleaseTarget{Season: 1, Episode: 1, ExactFile: heldPath}}
	return rel, HeldItem{ItemID: "7", InfoHash: testHash, Path: heldPath, Size: heldSize}
}

// heldState is what an open must leave as it found it, written out in
// full: Ether's payload caches, the remembered answers in their LRU order,
// the breaker, and the account's slots. The API counters are not in it:
// requests count (see heldAttempts).
type heldState string

func heldSnapshot(s *Service, e *entry) heldState {
	var b strings.Builder
	s.mu.RLock()
	fmt.Fprint(&b, s.known, s.payloadMeta, s.queued, s.queuedByHash)
	s.mu.RUnlock()
	if e.api != nil {
		e.api.mu.Lock()
		if e.api.learned != nil {
			for k, v := range e.api.learned.All() {
				fmt.Fprintf(&b, " %v=%+v", k, v)
			}
		}
		e.api.mu.Unlock()
	}
	e.mu.Lock()
	fmt.Fprintf(&b, " breaker %v %s %+v", e.until, e.state, e.stats)
	e.mu.Unlock()
	e.sem.mu.Lock()
	fmt.Fprintf(&b, " slots %d/%d waiting %d", e.sem.used, e.sem.limit, e.sem.waiting)
	e.sem.mu.Unlock()
	s.playTrialsMu.Lock()
	var removals []string
	for k, p := range s.pendingRemovals {
		removals = append(removals, fmt.Sprintf("pending %v taken=%t refs=%d", k, p.taken.Load(), p.refs))
	}
	for k, tr := range s.playTrials {
		removals = append(removals, fmt.Sprintf("trial %v removing=%t", k, tr.removing))
	}
	if s.removedTrials != nil {
		for k := range s.removedTrials.All() {
			removals = append(removals, fmt.Sprintf("removed %v", k))
		}
	}
	sort.Strings(removals)
	fmt.Fprint(&b, " removals ", removals)
	s.playTrialsMu.Unlock()
	return heldState(b.String())
}

// heldStats is the account's API counters, the endpoint map copied.
func heldStats(e *entry) APICallStats {
	if e.api == nil {
		return APICallStats{}
	}
	st := e.api.apiStats()
	endpoints := map[string]int64{}
	for k, v := range st.Endpoints {
		endpoints[k] = v
	}
	st.Endpoints = endpoints
	return st
}

// heldCheckStats holds an open's requests to what any caller's requests
// do to the counters: attempts and the endpoint counts grow by the requests
// sent, the limit counts only on a throttled answer, and nothing else moves
// (no remembered, list or reuse hits).
func heldCheckStats(t *testing.T, before, after APICallStats, requests int64, throttled bool) {
	t.Helper()
	sum := func(m map[string]int64) (n int64) {
		for _, v := range m {
			n += v
		}
		return n
	}
	if got := after.Attempts - before.Attempts; got != requests {
		t.Errorf("API attempts grew by %d for %d requests", got, requests)
	}
	if got := sum(after.Endpoints) - sum(before.Endpoints); got != requests {
		t.Errorf("endpoint counts grew by %d for %d requests", got, requests)
	}
	if limited := after.Limited != before.Limited || after.HTTP429 != before.HTTP429; limited != throttled {
		t.Errorf("limit counts moved: %t (before %+v, after %+v)", limited, before, after)
	}
	before.Attempts, after.Attempts = 0, 0
	before.Endpoints, after.Endpoints = nil, nil
	before.Limited, after.Limited, before.HTTP429, after.HTTP429 = 0, 0, 0, 0
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("other API counters moved: before %+v, after %+v", before, after)
	}
}

// The one rule, on every kind Keep can hold an item on: an open uses only
// the recorded account and item. It reads the item by id and asks that
// file's link, each once and nothing else (no add, select, delete, list,
// queue, or other account: the fakes fail the test on any of them), and
// changes no state of Ether's own. It returns a payload only when the
// provider names the same item and hash, the item is finished, exactly one
// file has the recorded path and size and an id of its own (on Real-Debrid,
// selected), the release does not contradict that file, and the link is that file's,
// of no other size and usable now; everything else is ErrHeldUnavailable
// with the account's slot given back. Every request counts in the API
// counters.
func TestOpenHeldContract(t *testing.T) {
	rows := []struct {
		scenario string
		ok       bool
		reason   error // what the error must also wrap
		rel      func(*core.Release)
		item     func(*HeldItem)
	}{
		{scenario: "ready", ok: true},
		{scenario: "recorded leading slash", ok: true, item: func(it *HeldItem) { it.Path = "/" + heldPath }}, // compared in Keep's form
		{scenario: "gone"}, // TestHeldItemGone names each kind's reason
		{scenario: "other hash", reason: errHeldOtherItem},
		{scenario: "other id"},
		{scenario: "file not in item", reason: errFileMissing},
		{scenario: "size differs", reason: errFileMissing},
		{scenario: "file size zero", reason: errFileMissing},
		{scenario: "downloading", reason: errHeldNotReady},
		{scenario: "selection differs", reason: errHeldNotSelected},
		{scenario: "awaiting selection", reason: errHeldNotSelected},
		{scenario: "provider error"},
		{scenario: "auth", reason: ErrAuth},
		{scenario: "throttled"},
		{scenario: "link fails"},
		{scenario: "link size differs"},
		{scenario: "link size unknown", ok: true},
		{scenario: "later selected file", ok: true},
		{scenario: "omitted file id", reason: ErrListIncomplete},
		{scenario: "unlinked twin", reason: errHeldAmbiguous},
		{scenario: "unlinked file"},
		{scenario: "answer carries other items", ok: true},
		{scenario: "unreadable file entry", reason: ErrListIncomplete},
		{scenario: "file id written another way"},
		{scenario: "recorded file id written another way"},
		{scenario: "zero file id", ok: true},
		{scenario: "millisecond link expiry", reason: errHeldLinkStale},
		{scenario: "duplicate file ids"},
		{scenario: "duplicate path"},
		{scenario: "case twin"},
		{scenario: "release targets another file", item: func(it *HeldItem) { it.Path = "Show/Show.S01E02.mkv" }},
		// The recorded path, size and unique id name one file, but Keep's
		// chooser finds the file twice on the complete list: Keep would not
		// bind it, so it is not opened.
		{scenario: "ambiguous pack", reason: errHeldNotChosen, rel: func(r *core.Release) { r.Target.ExactFile = "Show.S01E01.mkv" }},
		// Episode identity alone, no exact file.
		{scenario: "episode target", ok: true, rel: func(r *core.Release) { r.Target.ExactFile = "" }},
		{scenario: "release targets another episode", rel: func(r *core.Release) { r.Target = &core.ReleaseTarget{Season: 1, Episode: 2} }},
		// A target naming only an exact file: it must name the recorded file,
		// as the selector's exact-file match reads it.
		{scenario: "exact file only, the recorded one", ok: true, rel: func(r *core.Release) { r.Target = &core.ReleaseTarget{ExactFile: heldPath} }},
		{scenario: "exact file only, another", rel: func(r *core.Release) { r.Target = &core.ReleaseTarget{ExactFile: "Show/Show.S01E02.mkv"} }},
		{scenario: "file selector naming the recorded file", ok: true, rel: func(r *core.Release) {
			r.Target = &core.ReleaseTarget{FileSelector: &core.ReleaseFileSelector{Title: "show s01e01", Extensions: []string{"mkv"}}}
		}},
		{scenario: "file selector naming another", rel: func(r *core.Release) {
			r.Target = &core.ReleaseTarget{FileSelector: &core.ReleaseFileSelector{Title: "show s01e02", Extensions: []string{"mkv"}}}
		}},
		{scenario: "exact file only, written differently", ok: true, rel: func(r *core.Release) { r.Target = &core.ReleaseTarget{ExactFile: `\Show\Show.S01E01.mkv`} }},
		{scenario: "episode target in a pack", ok: true, rel: func(r *core.Release) { r.Target = &core.ReleaseTarget{Season: 1, Episode: 1} }},
		{scenario: "episode target in a pack, other episode recorded", rel: func(r *core.Release) { r.Target = &core.ReleaseTarget{Season: 1, Episode: 1} },
			item: func(it *HeldItem) { it.Path = "Show/Show.S01E02.mkv" }},
		{scenario: "zipped"},
		{scenario: "zip"},
		{scenario: "maintenance", reason: errKeepLookupAnswer},
		{scenario: "partial file"},
		{scenario: "progress 100.0", ok: true},
		{scenario: "expired link"},
		{scenario: "link inside the refresh margin"},
	}
	for _, fx := range heldFixtures() {
		for _, row := range rows {
			t.Run(fx.kind+"/"+row.scenario, func(t *testing.T) {
				if why, ok := fx.skip[row.scenario]; ok {
					t.Skip(why)
				}
				s, e, requests := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario(row.scenario), row.scenario), nil)
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				if row.rel != nil {
					row.rel(&rel)
				}
				if row.item != nil {
					row.item(&item)
				}
				caches := heldSeed(e.p)
				heldSeedAnswers(e)
				cachesBefore := caches()
				before := heldSnapshot(s, e)
				stats := heldStats(e)
				retryAt := time.Time{}
				if e.api != nil {
					retryAt = e.api.retryAt()
				}
				data, err := s.OpenHeld(t.Context(), rel, item)
				if after := heldSnapshot(s, e); after != before {
					t.Errorf("state changed:\n before %s\n after  %s", before, after)
				}
				if after := caches(); after != cachesBefore {
					t.Errorf("provider caches changed: before %s after %s", cachesBefore, after)
				}
				if e.api != nil {
					heldCheckStats(t, stats, heldStats(e), int64(requests.Load()), row.scenario == "throttled")
					// A throttled answer publishes the account's backoff, as for
					// any caller; nothing else moves it.
					if moved := !e.api.retryAt().Equal(retryAt); moved != (row.scenario == "throttled") {
						t.Errorf("account backoff moved: %t", moved)
					}
				}
				if !row.ok {
					if !errors.Is(err, ErrHeldUnavailable) || data != nil {
						t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable", data, err)
					}
					if row.reason != nil && !errors.Is(err, row.reason) {
						t.Errorf("OpenHeld: %v; want it to wrap %v", err, row.reason)
					}
					if strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), "://") {
						t.Errorf("error carries the key or a link: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("OpenHeld: %v", err)
				}
				p, err := DecodePayload(data)
				if err != nil {
					t.Fatal(err)
				}
				if p.Provider != item.ProviderID || p.Kind != fx.kind || p.TorrentID != "7" || p.InfoHash != testHash ||
					keepPath(p.Path) != heldPath || p.Size != heldSize || p.URL == "" || p.ReleaseID != rel.ID || p.Key != payloadKey(rel) {
					t.Errorf("payload = %+v", p)
				}
				// The file and link are the recorded file's, of the asked item.
				recID := ""
				for _, f := range heldScenario(row.scenario).files {
					if f.path == heldPath {
						recID = f.id
					}
				}
				wantID, wantURL := map[string]string{
					config.DebridRealDebrid: recID, config.DebridAllDebrid: "https://ad.invalid/l/" + recID, config.DebridTorBox: recID,
					config.DebridDebridLink: "f" + recID, config.DebridTorrin: heldPath, config.DebridOffcloud: "f" + recID,
				}[fx.kind], map[string]string{
					config.DebridRealDebrid: "https://cdn.rd.invalid/f", config.DebridAllDebrid: "https://cdn.ad.invalid/f", config.DebridTorBox: "https://cdn.tb.invalid/f",
					config.DebridDebridLink: "https://cdn.dl.invalid/" + recID, config.DebridTorrin: "https://cdn.torrin.invalid/" + recID + "?",
					config.DebridOffcloud: "https://cdn.oc.invalid/" + recID,
				}[fx.kind]
				if p.FileID != wantID || !strings.HasPrefix(p.URL, wantURL) || fx.kind != config.DebridTorrin && p.URL != wantURL {
					t.Errorf("payload file %q link %q; want %q and %q", p.FileID, p.URL, wantID, wantURL)
				}
				if requests.Load() == 0 {
					t.Error("no request reached the recorded account")
				}
			})
		}
	}
}

// TestHeldItemGone: only the read of the item by id, answered with the
// provider's own no-such-item answer, says the item is gone. A failed link,
// an answer that cannot be read and an empty one do not, although they read
// as gone elsewhere. Debrid-Link has no such answer.
func TestHeldItemGone(t *testing.T) {
	item := map[string]string{
		config.DebridRealDebrid: "GET /torrents/info/7", config.DebridAllDebrid: "GET /v4.1/magnet/status", config.DebridTorBox: "GET /torrents/mylist",
		config.DebridDebridLink: "GET /seedbox/list", config.DebridTorrin: "GET " + torrinJobsPath + "/7", config.DebridOffcloud: "POST /cloud/status",
	}
	empty := map[string]string{
		config.DebridRealDebrid: `{}`, config.DebridAllDebrid: `{"status":"success","data":{"magnets":[]}}`, config.DebridTorBox: `{"success":true,"data":{}}`,
		config.DebridDebridLink: `{"success":true,"value":[]}`, config.DebridTorrin: `{}`, config.DebridOffcloud: `{}`,
	}
	link := map[string][2]string{
		config.DebridRealDebrid: {"POST /unrestrict/link", `{"download":""}`}, config.DebridAllDebrid: {"POST /v4/link/unlock", `{"status":"success","data":{"link":""}}`},
		config.DebridTorBox: {"GET /torrents/requestdl", `{"success":true,"data":""}`},
	}
	states := map[string][3]string{ // as answered, one no one documents, one of another type
		config.DebridRealDebrid: {`"downloaded"`, `"resting"`, `7`}, config.DebridAllDebrid: {`"statusCode":4`, `"statusCode":99`, `"statusCode":"x"`},
		config.DebridTorBox: {`"download_state":"cached","download_present":true,"download_finished":true`,
			`"download_state":"resting","download_present":false,"download_finished":false`, `"download_state":"cached","download_present":"yes","download_finished":true`},
		config.DebridDebridLink: {`"status":100,"downloadPercent":100`, `"status":-1,"downloadPercent":100`, `"status":4,"downloadPercent":"most"`},
		config.DebridTorrin:     {`"complete"`, `"resting"`, `7`},
		config.DebridOffcloud:   {`"downloaded"`, `"resting"`, `7`},
	}
	// Whether an answer about an item names its torrent.
	names := func(kind string) bool { return kind != config.DebridOffcloud }
	// Answers after which nothing is known about the item.
	open := []string{"an answer without the item", "an answer that cannot be read", "not found, in other words", "HTTP 410 and nothing else", "no link", "no files",
		"a state it does not know", "a state of another type", "no hash", "a file's progress of another type"}
	for _, fx := range heldFixtures() {
		swap := func(a map[string]lookupAnswer, from, to string) bool {
			body := a[item[fx.kind]].body
			if !strings.Contains(body, from) {
				t.Fatalf("%s: no %s in %s", fx.kind, from, body)
			}
			a[item[fx.kind]] = lookupAnswer{200, strings.Replace(body, from, to, 1)}
			return true
		}
		state := func(n int) func(map[string]lookupAnswer) bool {
			return func(a map[string]lookupAnswer) bool { return swap(a, states[fx.kind][0], states[fx.kind][n+1]) }
		}
		for _, row := range []struct {
			name, scenario string
			change         func(map[string]lookupAnswer) bool // false: not on this kind
			want           bool
		}{
			{"no such item", "gone", nil, fx.kind != config.DebridDebridLink},
			{"an answer without the item", "ready", func(a map[string]lookupAnswer) bool {
				a[item[fx.kind]] = lookupAnswer{200, empty[fx.kind]}
				return true
			}, false},
			{"an answer that cannot be read", "ready", func(a map[string]lookupAnswer) bool { a[item[fx.kind]] = lookupAnswer{200, `<html>`}; return true }, false},
			{"not found, in other words", "ready", func(a map[string]lookupAnswer) bool { a[item[fx.kind]] = lookupAnswer{404, `not here`}; return true }, false},
			{"no link", "ready", func(a map[string]lookupAnswer) bool {
				l, ok := link[fx.kind]
				a[l[0]] = lookupAnswer{200, l[1]}
				return ok
			}, false},
			{"no files", "ready", func(a map[string]lookupAnswer) bool {
				a["POST /v4/magnet/files"] = lookupAnswer{200, `{"status":"success","data":{"magnets":[]}}`}
				return fx.kind == config.DebridAllDebrid
			}, false},
			{"file missing", "file not in item", nil, false},
			{"HTTP 410 and nothing else", "ready", func(a map[string]lookupAnswer) bool { a[item[fx.kind]] = lookupAnswer{410, `{}`}; return true }, false},
			{"a state it does not know", "ready", state(0), false},
			{"a state of another type", "ready", state(1), false},
			{"no hash", "ready", func(a map[string]lookupAnswer) bool {
				return names(fx.kind) && swap(a, fmt.Sprintf("%q", strings.ToUpper(testHash)), "null")
			}, false},
			{"a file's progress of another type", "ready", func(a map[string]lookupAnswer) bool {
				return fx.kind == config.DebridDebridLink && swap(a, `/1","downloadPercent":100`, `/1","downloadPercent":"most"`)
			}, false},
			{"not finished", "downloading", nil, false},
			{"other hash", "other hash", func(map[string]lookupAnswer) bool { return names(fx.kind) }, false},
			{"auth", "auth", nil, false},
		} {
			t.Run(fx.kind+"/"+row.name, func(t *testing.T) {
				answers := fx.answers(heldScenario(row.scenario), row.scenario)
				if row.change != nil && !row.change(answers) {
					t.Skip("not on this kind")
				}
				s, e, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), answers, nil)
				rel, held := heldRelease()
				held.ProviderID, held.CredentialFP = e.config().ID, e.accountFP()
				_, err := s.OpenHeld(t.Context(), rel, held)
				if !errors.Is(err, ErrHeldUnavailable) || HeldItemGone(err) != row.want {
					t.Errorf("gone=%t: %v", HeldItemGone(err), err)
				}
				// The reason says "gone" exactly then, and nothing about an
				// item whose answer leaves its state open.
				reason := HeldOpenReason(err)
				if (reason == "gone") != row.want || (slices.Contains(open, row.name) || row.scenario == "gone" && !row.want) && reason != "unavailable" {
					t.Errorf("reason %q: %v", reason, err)
				}
			})
		}
	}
}

// An answer that carries the account's own key, or a link that cannot be
// read, is refused as at an ordinary open. It says nothing about the item, on
// the open and on a renewal alike.
func TestHeldOpenGuardsAnswers(t *testing.T) {
	for _, fx := range heldFixtures() {
		for _, tc := range []struct{ name, from, to string }{
			{"the key in another file's name", "Show.S01E02.mkv", testKey + ".mkv"},
			{"the key in the link", "https://cdn.", "https://" + testKey + ".cdn."},
			{"a malformed link", "https://cdn.", "https://%zz.cdn."},
			{"a link of another scheme", "https://cdn.", "file://cdn."},
		} {
			for _, renewal := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/renewal=%t", fx.kind, tc.name, renewal), func(t *testing.T) {
					allowed := heldOnce(fx.allowed)
					for req := range allowed {
						allowed[req] = 2
					}
					it := heldScenario("ready")
					if !strings.Contains(tc.from, "://") {
						it.files = append(it.files, heldFileSpec{"3", "Show/Show.S01E02.mkv", heldSize, true, false, "100"})
					}
					answers := fx.answers(it, "ready")
					good := maps.Clone(answers)
					changed := false
					for req, a := range answers {
						body := strings.ReplaceAll(a.body, tc.from, tc.to)
						changed = changed || body != a.body
						answers[req] = lookupAnswer{a.status, body}
					}
					if !changed {
						t.Fatal("the answer is as before")
					}
					bad := maps.Clone(answers)
					if renewal {
						maps.Copy(answers, good)
					}
					s, e, _ := heldTestService(t, fx.kind, allowed, answers, nil)
					rel, item := heldRelease()
					item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
					data, err := s.OpenHeld(t.Context(), rel, item)
					if renewal {
						if err != nil {
							t.Fatal(err)
						}
						p, _ := DecodePayload(data)
						maps.Copy(answers, bad)
						_, err = s.Refresh(t.Context(), p, true)
					}
					if !errors.Is(err, ErrTransient) || HeldOpenReason(err) != "unavailable" || strings.Contains(err.Error(), testKey) {
						t.Fatalf("%q: %v", HeldOpenReason(err), err)
					}
				})
			}
		}
	}
}

// A link the provider refuses after it named the item is the link's: the
// item was just read as present, so whatever words the refusal uses, the copy
// is not gone. A link answer that says nothing leaves it unavailable.
func TestHeldLinkRefused(t *testing.T) {
	for kind, tc := range map[string]struct {
		req  string
		rows map[string]lookupAnswer
	}{
		config.DebridRealDebrid: {"POST /unrestrict/link", map[string]lookupAnswer{
			"no such file": {404, `{"error":"unknown_ressource","error_code":7}`}, "file unavailable": {503, `{"error":"unavailable_file","error_code":24}`}, "bare 503": {503, `{}`}}},
		config.DebridAllDebrid: {"POST /v4/link/unlock", map[string]lookupAnswer{
			"link down": {200, `{"status":"error","error":{"code":"LINK_DOWN","message":"x"}}`}, "magnet words": {200, `{"status":"error","error":{"code":"MAGNET_INVALID_ID","message":"x"}}`},
			"link down, as a server error": {503, `{"status":"error","error":{"code":"LINK_DOWN","message":"x"}}`}, "bare 503": {503, `{}`}}},
		config.DebridTorBox: {"GET /torrents/requestdl", map[string]lookupAnswer{
			"no such item": {404, `{"success":false,"error":"ITEM_NOT_FOUND","detail":"x"}`}, "bare 404": {404, `{}`},
			"no such item, as a server error": {503, `{"success":false,"error":"ITEM_NOT_FOUND","detail":"x"}`}, "bare 503": {503, `{}`}}},
	} {
		for name, answer := range tc.rows {
			t.Run(kind+"/"+name, func(t *testing.T) {
				i := slices.IndexFunc(heldFixtures(), func(fx heldFixture) bool { return fx.kind == kind })
				fx := heldFixtures()[i]
				answers := fx.answers(heldScenario("ready"), "ready")
				answers[tc.req] = answer
				s, e, _ := heldTestService(t, kind, heldOnce(fx.allowed), answers, nil)
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				_, err := s.OpenHeld(t.Context(), rel, item)
				want := "link"
				if name == "bare 503" {
					want = "unavailable"
				}
				if !errors.Is(err, ErrHeldUnavailable) || HeldOpenReason(err) != want || HeldItemGone(err) || errors.Is(err, ErrGone) {
					t.Fatalf("%q, gone=%t: %v", HeldOpenReason(err), HeldItemGone(err), err)
				}
			})
		}
	}
}

// Refusals before any request: input that names no exact file or a
// release that may not play, credentials that are not the recorded ones, an
// account in a pacing cooldown or with its breaker open or its media paused,
// a refusal the account remembers, a removal of the item registered (taken
// up or not) or already done, and a kind that cannot keep the contract.
// None sends a request or changes anything.
func TestOpenHeldRefusesWithoutRequests(t *testing.T) {
	fx := heldFixtures()[0] // Real-Debrid
	for _, tc := range []struct {
		name  string
		want  error
		setup func(s *Service, e *entry, rel *core.Release, item *HeldItem)
	}{
		{"zero recorded size", nil, func(_ *Service, _ *entry, _ *core.Release, item *HeldItem) { item.Size = 0 }},
		{"no recorded path", nil, func(_ *Service, _ *entry, _ *core.Release, item *HeldItem) { item.Path = "/" }},
		{"executable payload", core.ErrNotMediaFile, func(_ *Service, _ *entry, rel *core.Release, _ *HeldItem) { rel.ExecutablePayload = true }},
		{"other credentials", nil, func(_ *Service, _ *entry, _ *core.Release, item *HeldItem) {
			item.CredentialFP = "not-the-recorded-one"
		}},
		{"another account's id", nil, func(_ *Service, _ *entry, _ *core.Release, item *HeldItem) { item.ProviderID = "other-" + fx.kind }},
		{"breaker open", nil, func(_ *Service, e *entry, _ *core.Release, _ *HeldItem) {
			e.mu.Lock()
			e.until, e.state = obsTime.Add(time.Hour), "backoff"
			e.mu.Unlock()
		}},
		{"pacing cooldown", nil, func(_ *Service, e *entry, _ *core.Release, _ *HeldItem) {
			e.api.applyPause(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))
		}},
		{"media paused", nil, func(s *Service, _ *entry, _ *core.Release, _ *HeldItem) {
			s.mediaPaused = func(string, string) error { return core.ErrSourceUnavailable }
		}},
		{"hash refused", ErrBlockedHash, func(_ *Service, e *entry, _ *core.Release, _ *HeldItem) {
			e.api.writeAnswer(context.Background(), answerKey{hash: testHash}, learnedAnswer{verdict: answerBlockedHash}, e.api.now())
		}},
		{"too large remembered", ErrTooLarge, func(_ *Service, e *entry, _ *core.Release, _ *HeldItem) {
			e.api.writeAnswer(context.Background(), answerKey{hash: testHash}, learnedAnswer{verdict: answerTooLarge}, e.api.now())
		}},
		{"removal pending", nil, func(s *Service, e *entry, _ *core.Release, _ *HeldItem) {
			s.pendingRemovals = map[removalKey]*pendingRemoval{{e.accountFP(), "7"}: {refs: 1}}
		}},
		{"removal taken up", nil, func(s *Service, e *entry, _ *core.Release, _ *HeldItem) {
			p := &pendingRemoval{refs: 1}
			p.taken.Store(true) // the delete still runs: existence refuses
			s.pendingRemovals = map[removalKey]*pendingRemoval{{e.accountFP(), "7"}: p}
		}},
		{"removal of unknown account", nil, func(s *Service, _ *entry, _ *core.Release, _ *HeldItem) {
			s.pendingRemovals = map[removalKey]*pendingRemoval{{"", "7"}: {refs: 1}}
		}},
		{"removal running", nil, func(s *Service, e *entry, _ *core.Release, _ *HeldItem) {
			s.playTrials = map[leaseKey]*playTrial{{e.config().ID, "7"}: {removing: true}}
		}},
		{"removed", nil, func(s *Service, e *entry, _ *core.Release, _ *HeldItem) {
			s.removedTrials = lru.New(lru.Options[leaseKey, struct{}]{MaxEntries: 4})
			s.removedTrials.Add(leaseKey{e.config().ID, "7"}, struct{}{})
		}},
		{"caller already done", context.Canceled, func(_ *Service, _ *entry, _ *core.Release, _ *HeldItem) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, e, requests := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
			tc.setup(s, e, &rel, &item)
			ctx := t.Context()
			if tc.name == "caller already done" {
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			}
			before, stats := heldSnapshot(s, e), heldStats(e)
			for _, open := range []func() ([]byte, error){
				func() ([]byte, error) { return s.OpenHeld(ctx, rel, item) },
				func() ([]byte, error) { return NewIndexer(nil, s).FetchHeld(ctx, rel, item) },
			} {
				data, err := open()
				if !errors.Is(err, ErrHeldUnavailable) || data != nil {
					t.Fatalf("open = %q, %v; want ErrHeldUnavailable", data, err)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Errorf("open: %v; want it to wrap %v", err, tc.want)
				}
			}
			if n := requests.Load(); n != 0 {
				t.Errorf("%d requests sent", n)
			}
			if after := heldSnapshot(s, e); after != before {
				t.Errorf("state changed:\n before %s\n after  %s", before, after)
			}
			if after := heldStats(e); fmt.Sprint(after) != fmt.Sprint(stats) {
				t.Errorf("API counters moved: before %+v after %+v", stats, after)
			}
			if tc.name == "removal pending" && s.pendingRemovals[removalKey{e.accountFP(), "7"}].taken.Load() {
				t.Error("the pending removal was taken up")
			}
		})
	}
	// Kinds that cannot keep the contract: Premiumize and Debridge hold no
	// account item (cache and stream served), and a plugin's acquisition may
	// add. They answer unsupported without a request.
	t.Run("unsupported/plugin", func(t *testing.T) {
		s, _, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), nil, nil)
		plugin := &fakeProvider{kind: "plugin:example", calls: map[string]int{}}
		cfg := config.DebridProvider{Enabled: true, Kind: "plugin:example", ID: "plugin-1", APIKey: "plugin-key"}
		pe := newEntry(cfg, 4)
		pe.p = plugin
		s.entries = append(s.entries, pe)
		rel, item := heldRelease()
		item.ProviderID, item.CredentialFP = pe.config().ID, pe.accountFP()
		data, err := s.OpenHeld(t.Context(), rel, item)
		if !errors.Is(err, ErrHeldUnavailable) || !errors.Is(err, ErrUnsupported) || data != nil {
			t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable and ErrUnsupported", data, err)
		}
		plugin.mu.Lock()
		defer plugin.mu.Unlock()
		if len(plugin.calls) != 0 || plugin.adds != 0 {
			t.Errorf("plugin called: %v", plugin.calls)
		}
	})
	for _, kind := range []string{config.DebridPremiumize, config.DebridDebridge} {
		t.Run("unsupported/"+kind, func(t *testing.T) {
			s, e, requests := heldTestService(t, kind, nil, nil, nil)
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
			data, err := s.OpenHeld(t.Context(), rel, item)
			if !errors.Is(err, ErrHeldUnavailable) || !errors.Is(err, ErrUnsupported) || data != nil {
				t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable and ErrUnsupported", data, err)
			}
			if n := requests.Load(); n != 0 {
				t.Errorf("%d requests sent", n)
			}
		})
	}
}

// heldChange is something that happens to the account while an open waits
// for its slot or reads the item.
var heldChanges = []struct {
	name  string
	apply func(s *Service, e *entry)
}{
	{"credentials rotated", func(s *Service, e *entry) {
		// As UpdateConfig does: a new entry under the same id.
		cfg := e.config()
		cfg.APIKey = "rotated-key-789"
		ne := newEntry(cfg, 4)
		ne.p, ne.api = e.p, e.api
		s.mu.Lock()
		for i := range s.entries {
			if s.entries[i] == e {
				s.entries[i] = ne
			}
		}
		s.mu.Unlock()
	}},
	{"entry disabled", func(_ *Service, e *entry) {
		cfg := e.config()
		cfg.Enabled = false
		e.mu.Lock()
		e.cfg.Store(&cfg)
		e.mu.Unlock()
	}},
	{"hash refused", func(_ *Service, e *entry) {
		e.api.writeAnswer(context.Background(), answerKey{hash: testHash}, learnedAnswer{verdict: answerBlockedHash}, e.api.now())
	}},
	{"removal registered and taken up", func(s *Service, e *entry) {
		p := &pendingRemoval{refs: 1}
		p.taken.Store(true)
		s.playTrialsMu.Lock()
		s.pendingRemovals = map[removalKey]*pendingRemoval{{e.accountFP(), "7"}: p}
		s.playTrialsMu.Unlock()
	}},
}

// The account must still be the recorded one, unrefused and with no removal
// of the item registered, when the open sends its first request and when it
// accepts the answer: a change during the slot wait sends nothing, and a
// change during the read turns the answer down. The slot is given back.
func TestOpenHeldRechecksAfterWaiting(t *testing.T) {
	for _, fx := range heldFixtures() {
		for _, ch := range heldChanges {
			t.Run(fx.kind+"/slot wait/"+ch.name, func(t *testing.T) {
				s, e, requests := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				e.sem.mu.Lock()
				limit := e.sem.limit
				e.sem.used = limit
				e.sem.mu.Unlock()
				done := make(chan error, 1)
				go func() {
					_, err := s.OpenHeld(t.Context(), rel, item)
					done <- err
				}()
				for waiting := 0; waiting == 0; runtime.Gosched() {
					select {
					case err := <-done:
						t.Fatalf("OpenHeld returned before waiting for the slot: %v", err)
					default:
					}
					e.sem.mu.Lock()
					waiting = e.sem.waiting
					e.sem.mu.Unlock()
				}
				ch.apply(s, e)
				e.release()
				if err := <-done; !errors.Is(err, ErrHeldUnavailable) {
					t.Fatalf("OpenHeld: %v; want ErrHeldUnavailable", err)
				}
				if n := requests.Load(); n != 0 {
					t.Errorf("%d requests sent after the change", n)
				}
				e.sem.mu.Lock()
				used := e.sem.used
				e.sem.mu.Unlock()
				if used != limit-1 {
					t.Errorf("slots used %d, want %d", used, limit-1)
				}
			})
			t.Run(fx.kind+"/read/"+ch.name, func(t *testing.T) {
				var once sync.Once
				var s *Service
				var e *entry
				s, e, _ = heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), func(*http.Request) bool {
					once.Do(func() { ch.apply(s, e) })
					return false
				})
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				data, err := s.OpenHeld(t.Context(), rel, item)
				if !errors.Is(err, ErrHeldUnavailable) || data != nil {
					t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable", data, err)
				}
				e.sem.mu.Lock()
				used := e.sem.used
				e.sem.mu.Unlock()
				if used != 0 {
					t.Errorf("slots used %d after the open", used)
				}
			})
		}
	}
}

// The gate's reads that can wait come before every check of what is in
// memory: credentials rotated or the entry disabled while a remembered
// answer is read turn the open down, after the slot wait (no request is
// sent) and at the last gate (no payload is returned).
func TestOpenHeldGateReadsBeforeChecks(t *testing.T) {
	for _, fx := range heldFixtures() {
		for _, ch := range heldChanges[:2] {
			for _, at := range []struct {
				name string
				file bool // the read: the file's answer, else the hash's
				nth  int  // which such read of the open
			}{{"after the slot wait", false, 2}, {"last gate", true, 2}} {
				t.Run(fx.kind+"/"+at.name+"/"+ch.name, func(t *testing.T) {
					s, e, requests := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
					rel, item := heldRelease()
					item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
					read := heldReadAnswer
					t.Cleanup(func() { heldReadAnswer = read })
					reads, changed := 0, false
					heldReadAnswer = func(ctx context.Context, p *accountPacer, key answerKey, now time.Time) learnedAnswer {
						if (key.file != "") == at.file {
							if reads++; reads == at.nth {
								ch.apply(s, e) // while the read waits
								changed = true
							}
						}
						return read(ctx, p, key, now)
					}
					data, err := s.OpenHeld(t.Context(), rel, item)
					if !changed {
						t.Fatal("the read never came")
					}
					if !errors.Is(err, ErrHeldUnavailable) || data != nil {
						t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable", data, err)
					}
					if n := requests.Load(); !at.file && n != 0 {
						t.Errorf("%d requests sent after the change", n)
					}
				})
			}
		}
	}
}

// expiringContext is a deadline the test ends by hand: Err is
// DeadlineExceeded once expire ran, with no clock involved.
type expiringContext struct {
	context.Context
	done chan struct{}
}

func (c *expiringContext) Done() <-chan struct{} { return c.done }

func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// The caller's time running out mid-read (the play-start deadline, or a
// cancellation) ends the open with ErrHeldUnavailable wrapping the
// caller's error, the slot given back and nothing changed.
func TestOpenHeldCallerDeadline(t *testing.T) {
	for _, fx := range heldFixtures() {
		for _, want := range []error{context.DeadlineExceeded, context.Canceled} {
			t.Run(fx.kind+"/"+want.Error(), func(t *testing.T) {
				var ctx context.Context
				var end func()
				if want == context.Canceled {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(t.Context())
					end = cancel
				} else {
					c := &expiringContext{Context: t.Context(), done: make(chan struct{})}
					ctx, end = c, func() { close(c.done) }
				}
				s, e, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), func(r *http.Request) bool {
					end()
					<-r.Context().Done()
					return true
				})
				rel, item := heldRelease()
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				caches := heldSeed(e.p)
				cachesBefore := caches()
				before := heldSnapshot(s, e)
				data, err := s.OpenHeld(ctx, rel, item)
				if !errors.Is(err, ErrHeldUnavailable) || !errors.Is(err, want) || data != nil {
					t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable and %v", data, err, want)
				}
				if after := heldSnapshot(s, e); after != before {
					t.Errorf("state changed:\n before %s\n after  %s", before, after)
				}
				if after := caches(); after != cachesBefore {
					t.Errorf("provider caches changed: before %s after %s", cachesBefore, after)
				}
			})
		}
	}
}

// heldPrivateRelease is a private release whose tracker magnet is kept
// apart from its public locator.
func heldPrivateRelease(passkey string) core.Release {
	rel, _ := heldRelease()
	rel.Private = true
	rel.SetTorrentSource("magnet:?xt=urn:btih:"+testHash+"&tr=https%3A%2F%2Ftracker.invalid%2F"+passkey+"%2Fannounce", nil)
	return rel
}

// The payload is the one ordinary acquisition builds for the same item
// (acquireOn given the item id, choosing with the ordinary selector), byte
// for byte, on every kind, for a public and a private release.
func TestOpenHeldPayloadParity(t *testing.T) {
	for _, fx := range heldFixtures() {
		for _, private := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/private=%t", fx.kind, private), func(t *testing.T) {
				rel, item := heldRelease()
				if private {
					rel = heldPrivateRelease("passkey")
				}
				s, e, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
				item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
				held, err := s.OpenHeld(t.Context(), rel, item)
				if err != nil {
					t.Fatalf("OpenHeld: %v", err)
				}
				o, oe, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
				magnet := rel.TorrentMagnet()
				if magnet == "" {
					magnet = bareMagnet(testHash)
				}
				base := Payload{Key: payloadKey(rel), ReleaseID: rel.ID, InfoHash: testHash, Magnet: magnet, Private: rel.Private, Target: rel.Target, Release: rel.Name, TorrentID: "7"}
				ordinary, err := o.acquireOn(t.Context(), oe, base, func(files []File) (File, error) { return chooseReleaseFile(files, rel) }, false, true)
				if err != nil {
					t.Fatalf("acquireOn: %v", err)
				}
				// The held marker, its account and what the file was chosen by
				// are what ordinary acquisition does not set: compare the rest.
				hp, err := DecodePayload(held)
				if err != nil || !hp.Held {
					t.Fatalf("held payload not marked: %v", err)
				}
				hp.Held, hp.HeldAccount, hp.HeldChoice = false, "", nil
				if got, want := string(hp.Encode()), string(ordinary.Encode()); got != want {
					t.Errorf("payloads differ:\n held     %s\n ordinary %s", got, want)
				}
				if p, _ := DecodePayload(held); p.Private != private || p.Magnet != magnet {
					t.Errorf("payload private %t magnet %q", p.Private, p.Magnet)
				}
			})
		}
	}
}

// FetchHeld shares nothing between callers: two concurrent opens of the same
// item for the same private release, known to each caller by its own
// tracker passkey (the public locators are the same), each send their own
// requests and get their own payload.
func TestFetchHeldSharesNothing(t *testing.T) {
	fx := heldFixtures()[0]
	both := make(chan struct{})
	var reads atomic.Int32
	// Each open sends the item read and the link once: twice in all.
	allowed := map[string]int{}
	for req := range fx.allowed {
		allowed[req] = 2
	}
	s, e, _ := heldTestService(t, fx.kind, allowed, fx.answers(heldScenario("ready"), "ready"), func(r *http.Request) bool {
		if r.URL.Path == "/torrents/info/7" {
			if reads.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(10 * time.Second):
				t.Error("the second open never reached the provider: the opens were shared")
			}
		}
		return false
	})
	x := NewIndexer(nil, s)
	_, item := heldRelease()
	item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
	rels := []core.Release{heldPrivateRelease("passkey-one"), heldPrivateRelease("passkey-two")}
	results := make([][]byte, len(rels))
	var wg sync.WaitGroup
	for i, rel := range rels {
		wg.Go(func() {
			data, err := x.FetchHeld(t.Context(), rel, item)
			if err != nil {
				t.Errorf("FetchHeld: %v", err)
			}
			results[i] = data
		})
	}
	wg.Wait()
	if n := reads.Load(); n != 2 {
		t.Errorf("%d item reads, want 2", n)
	}
	for i, rel := range rels {
		p, err := DecodePayload(results[i])
		if err != nil {
			t.Fatal(err)
		}
		if magnet := rel.TorrentMagnet(); p.Private != rel.Private || p.Magnet != magnet {
			t.Errorf("open %d: private %t magnet %q", i, p.Private, p.Magnet)
		}
	}
}

// A refused file is turned down after the item read and before any link
// request (the link endpoints are off the allowlist here).
func TestOpenHeldRemembersRefusedFile(t *testing.T) {
	for _, fx := range heldFixtures() {
		t.Run(fx.kind, func(t *testing.T) {
			allowed := map[string]bool{}
			for req := range fx.allowed {
				// The link requests, by path.
				allowed[req] = !strings.Contains(req, "/unrestrict/link") && !strings.Contains(req, "/link/unlock") && !strings.Contains(req, "/torrents/requestdl")
			}
			s, e, _ := heldTestService(t, fx.kind, heldOnce(allowed), fx.answers(heldScenario("ready"), "ready"), nil)
			if e.api == nil {
				t.Skip("no remembered answers on " + fx.kind)
			}
			id := map[string]string{config.DebridRealDebrid: "1", config.DebridAllDebrid: "https://ad.invalid/l/1", config.DebridTorBox: "1", config.DebridDebridLink: "f1", config.DebridTorrin: heldPath, config.DebridOffcloud: "f1"}[fx.kind]
			e.api.writeAnswer(t.Context(), fileAnswerKey(testHash, heldPath, heldSize, id), learnedAnswer{verdict: answerBlockedFile}, e.api.now())
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
			before := heldSnapshot(s, e)
			data, err := s.OpenHeld(t.Context(), rel, item)
			if !errors.Is(err, ErrHeldUnavailable) || !errors.Is(err, ErrBlockedFile) || data != nil {
				t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable and ErrBlockedFile", data, err)
			}
			if after := heldSnapshot(s, e); after != before {
				t.Errorf("state changed:\n before %s\n after  %s", before, after)
			}
		})
	}
}

// A media pause of the link's own host (a CDN edge the account's media is
// refused from) turns the answer down once the link is known, as a stored
// payload's reuse does.
func TestOpenHeldLinkHostPaused(t *testing.T) {
	for _, fx := range heldFixtures() {
		t.Run(fx.kind, func(t *testing.T) {
			s, e, requests := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
			s.mediaPaused = func(_, raw string) error {
				if strings.Contains(raw, "cdn.") {
					return core.ErrSourceUnavailable
				}
				return nil
			}
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
			before := heldSnapshot(s, e)
			data, err := s.OpenHeld(t.Context(), rel, item)
			if !errors.Is(err, ErrHeldUnavailable) || !errors.Is(err, core.ErrSourceUnavailable) || data != nil {
				t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable and the pause", data, err)
			}
			if requests.Load() == 0 {
				t.Error("refused before the link was known")
			}
			if after := heldSnapshot(s, e); after != before {
				t.Errorf("state changed:\n before %s\n after  %s", before, after)
			}
		})
	}
}

// heldExactFile is the playback selector's exact-file match: for every case
// of that match, a one-file item opens under ChooseFile exactly when
// heldExactFile accepts the file, so the two cannot drift apart.
func TestHeldExactFileMatchesChooseFile(t *testing.T) {
	for _, c := range []struct{ file, exact string }{
		{"Show/Show.S01E01.mkv", ""},
		{"Show/Show.S01E01.mkv", "Show/Show.S01E01.mkv"},
		{"/Show/Show.S01E01.mkv", "Show/Show.S01E01.mkv"},
		{"Show/Show.S01E01.mkv", "/Show/Show.S01E01.mkv"},
		{`Show\Show.S01E01.mkv`, "Show/Show.S01E01.mkv"},
		{"Show/Show.S01E01.mkv", `\Show\Show.S01E01.mkv`},
		{"Pack/Show/Show.S01E01.mkv", "Show/Show.S01E01.mkv"},
		{"Show/Show.S01E01.mkv", "Pack/Show/Show.S01E01.mkv"},
		{"Show/Show.S01E01.mkv", "Show.S01E01.mkv"},
		{"Show.S01E01.mkv", "Show.S01E01.mkv"},
		{"Show/Show.S01E01.mkv", "Show/Show.S01E02.mkv"},
		{"Show/Show.S01E01.mkv", "Show.S01E02.mkv"},
		{"A/Show.S01E01.mkv", "B/Show.S01E01.mkv"},
		{"Show/Show.S01E01.mkv", "show/show.s01e01.mkv"},
		{"Show/XShow.S01E01.mkv", "Show.S01E01.mkv"},
		{"Show/XShow.S01E01.mkv", "Show/Show.S01E01.mkv"},
		{"Show/Show.S01E01.mkv", "how/Show.S01E01.mkv"},
		{"Show/Show.S01E01.mkv", "Show/"},
		{"Show/Show.S01E01.mkv", "/"},
	} {
		_, err := ChooseFile([]File{{Path: c.file, Size: 1}}, &core.ReleaseTarget{ExactFile: c.exact, AllowNonVideo: true})
		if got, want := heldExactFile(c.file, c.exact), err == nil; got != want {
			t.Errorf("heldExactFile(%q, %q) = %t; ChooseFile matches: %t (%v)", c.file, c.exact, got, want, err)
		}
		target := &core.ReleaseTarget{ExactFile: c.exact, AllowNonVideo: true}
		if got := heldTargetFile(c.file, target); got != (err == nil) {
			t.Errorf("heldTargetFile(%q, exact %q) = %t; ChooseFile matches: %t", c.file, c.exact, got, err == nil)
		}
	}
	// A file selector, read by heldTargetFile as ChooseFile reads it for a
	// one-file list (an outer archive alone is inspected for its member).
	sel := func(title string, alt []string, exts []string, preferred, excluded []string) *core.ReleaseFileSelector {
		return &core.ReleaseFileSelector{Title: title, AlternateTitles: alt, Extensions: exts, PreferredTags: preferred, ExcludedTags: excluded}
	}
	mkv := []string{"mkv"}
	for _, c := range []struct {
		file string
		sel  *core.ReleaseFileSelector
	}{
		{"Show/Show.S01E01.mkv", sel("show s01e01", nil, mkv, nil, nil)},
		{"Show.S01E01.mkv", sel("show s01e01", nil, mkv, nil, nil)},
		{`Show\Show.S01E01.mkv`, sel("show s01e01", nil, mkv, nil, nil)},
		{"Show/Show.S01E01.mkv", sel("show s01e02", nil, mkv, nil, nil)},
		{"Show/Show.S01E01.mkv", sel("show s01e01", nil, []string{"mp4"}, nil, nil)},
		{"Show/Show.S01E01.MKV", sel("show s01e01", nil, mkv, nil, nil)},
		{"Show/Other.mkv", sel("show s01e01", []string{"other"}, mkv, nil, nil)},
		{"Show/Show.S01E01 [Director's Cut].mkv", sel("show s01e01", nil, mkv, []string{"director s cut"}, nil)},
		{"Show/Show.S01E01 [Sample].mkv", sel("show s01e01", nil, mkv, nil, []string{"sample"})},
		{"Show/.Show.S01E01.mkv", sel("show s01e01", nil, mkv, nil, nil)},
		{"Show/Show.S01E01.zip", sel("show s01e01", nil, mkv, nil, nil)},
		{"Show/Other.rar", sel("show s01e01", nil, mkv, nil, nil)},
		{"Show/Other.txt", sel("show s01e01", nil, mkv, nil, nil)},
	} {
		target := &core.ReleaseTarget{FileSelector: c.sel}
		_, err := ChooseFile([]File{{Path: c.file, Size: 1}}, target)
		if got := heldTargetFile(c.file, target); got != (err == nil) {
			t.Errorf("heldTargetFile(%q, selector %+v) = %t; ChooseFile matches: %t (%v)", c.file, *c.sel, got, err == nil, err)
		}
	}
}

const (
	heldVerified = "verified against the recorded path"
	heldContract = "the caller's contract"
	heldNone     = "not file-selecting"
)

// heldTargetFields classifies every field of a release target for the open:
// verified against the recorded path, left to the caller's contract
// (OpenHeld is called with the release the binding was made from, whose
// file Keep chose under that target), or not about which file.
var heldTargetFields = map[string]string{
	// heldTargetFile, pinned to ChooseFile.
	"ExactFile": heldVerified, "FileSelector": heldVerified,
	// fileIdentityMatches and chosenFileMatchesTarget, the checks a stored
	// payload's reuse makes.
	"Season": heldVerified, "Episode": heldVerified, "Aliases": heldVerified, "CanonicalSeason": heldVerified,
	"CanonicalEpisode": heldVerified, "PackID": heldVerified, "Cour": heldVerified, "CourEpisode": heldVerified,
	"Anime": heldVerified, "BroadcastDate": heldVerified, "CrosswalkPack": heldVerified, "EpisodeTitle": heldVerified,
	"ExpectedIDs": heldVerified, "ReportedIDs": heldVerified, "ShowTitles": heldVerified, "ShowYear": heldVerified,
	"SpecialTitles": heldVerified,
	// Read by the one-file ChooseFile inside chosenFileMatchesTarget when
	// the target names an episode. Without an episode AirDate and
	// AbsoluteEpisode select nothing in ChooseFile either; a special's
	// number with neither season nor episode would, and is left to the
	// caller's contract (the one target that sets it names the episode).
	"AbsoluteEpisode": heldVerified, "AddonSpecialEpisode": heldVerified, "AirDate": heldVerified,
	// A choice among the item's files or inside the file: an index into
	// the torrent's own list, a movie in a collection, a language version,
	// a hint, non-video eligibility, an archive member, a track, a type.
	"FileIndex": heldContract, "MovieTitles": heldContract, "MovieYear": heldContract, "WantedLanguages": heldContract,
	"OriginalLanguage": heldContract, "FileName": heldContract, "AllowNonVideo": heldContract, "Member": heldContract,
	"MemberIndex": heldContract, "Track": heldContract, "MIME": heldContract,
	// Of a pack that holds several shows; no stored target has it.
	"PackTitles": heldContract,
	// The proof behind Season/Episode, and a password.
	"SeasonSplit": heldNone, "EpisodeOrder": heldNone, "ArchivePassword": heldNone,
}

// Every field of a release target is classified, so a new one cannot slip
// past the open.
func TestHeldTargetFieldsClassified(t *testing.T) {
	typ := reflect.TypeFor[core.ReleaseTarget]()
	seen := map[string]bool{}
	for i := range typ.NumField() {
		name := typ.Field(i).Name
		seen[name] = true
		if _, ok := heldTargetFields[name]; !ok {
			t.Errorf("ReleaseTarget.%s is not classified: decide whether OpenHeld verifies it against the recorded path, leaves it to the caller's contract, or it does not select a file", name)
		}
	}
	for name := range heldTargetFields {
		if !seen[name] {
			t.Errorf("classified field %s is not in ReleaseTarget", name)
		}
	}
}

// Each field classified as verified changes the open's answer for some
// file: the row's target gives want, and the same target without that field
// gives the opposite. A field whose check went missing fails its row; a
// verified field without a row fails too.
func TestHeldFileFitsReadsEachVerifiedField(t *testing.T) {
	ids := func(expected, reported int64) (core.IDs, core.IDs) {
		return core.IDs{TMDB: expected}, core.IDs{TMDB: reported}
	}
	conflictE, conflictR := ids(999, 1)
	rows := []struct {
		field  string
		path   string
		target core.ReleaseTarget
		want   bool
	}{
		{"ExactFile", heldPath, core.ReleaseTarget{ExactFile: "Show/Show.S01E02.mkv"}, false},
		{"FileSelector", heldPath, core.ReleaseTarget{FileSelector: &core.ReleaseFileSelector{Title: "show s01e02", Extensions: []string{"mkv"}}}, false},
		{"Season", heldPath, core.ReleaseTarget{Season: 1, Episode: 1}, true},
		{"Episode", heldPath, core.ReleaseTarget{Episode: 1}, false},
		{"Aliases", heldPath, core.ReleaseTarget{Season: 1, Episode: 2, Aliases: []core.EpisodeNumber{{Season: 1, Episode: 1}}}, true},
		{"CanonicalSeason", heldPath, core.ReleaseTarget{Season: 1, Episode: 5, CanonicalSeason: 1, CanonicalEpisode: 1}, true},
		{"CanonicalEpisode", heldPath, core.ReleaseTarget{Season: 1, Episode: 5, CanonicalSeason: 1, CanonicalEpisode: 1}, true},
		{"PackID", heldPath, core.ReleaseTarget{Season: 1, Episode: 5, CanonicalSeason: 1, CanonicalEpisode: 1, PackID: "x"}, false},
		{"Cour", "Show.S01E13.Cour.2.mkv", core.ReleaseTarget{Season: 1, Episode: 13, Cour: 1}, false},
		{"CourEpisode", "[Group] Night Harbor S01 Part 2 - 01 (1080p).mkv", core.ReleaseTarget{Season: 1, Episode: 13, Cour: 2, CourEpisode: 1}, true},
		{"Anime", "Show.S01E13.Cour.2.mkv", core.ReleaseTarget{Season: 1, Episode: 13, Anime: true}, false},
		{"BroadcastDate", "Show/Show.2024.01.15.mkv", core.ReleaseTarget{BroadcastDate: "2024-01-15"}, false},
		{"CrosswalkPack", heldPath, core.ReleaseTarget{Season: 1, Episode: 1, CrosswalkPack: &core.EpisodeCrosswalkMatch{Safe: []core.EpisodeNumber{{Season: 1, Episode: 2}}}}, false},
		{"EpisodeTitle", "Night Harbor Special The Long Pass [1080p].mkv", core.ReleaseTarget{Episode: 5, EpisodeTitle: "The Long Pass"}, true},
		{"ExpectedIDs", heldPath, core.ReleaseTarget{Season: 1, Episode: 1, ExpectedIDs: conflictE, ReportedIDs: conflictR}, false},
		{"ReportedIDs", heldPath, core.ReleaseTarget{Season: 1, Episode: 1, ExpectedIDs: conflictE, ReportedIDs: conflictR}, false},
		{"ShowTitles", "Show/Show.S00E02.Show.mkv", core.ReleaseTarget{Episode: 2, ShowTitles: []string{"Show"}}, true},
		{"ShowYear", "Show (2010)/Show.2010.S01E01.mkv", core.ReleaseTarget{ShowYear: 1999}, false},
		{"SpecialTitles", "Night Harbor Specials/Sea vs Sky/Night Harbor.S00E09.mkv", core.ReleaseTarget{Episode: 9, SpecialTitles: []string{"Sea vs Sky"}}, false},
		{"AbsoluteEpisode", "Show/Show - 13.mkv", core.ReleaseTarget{Season: 1, Episode: 1, AbsoluteEpisode: 13}, true},
		{"AddonSpecialEpisode", "Show/Show.S00E09.mkv", core.ReleaseTarget{Episode: 5, AddonSpecialEpisode: 9}, true},
		{"AirDate", "Show/Show.2024.01.15.mkv", core.ReleaseTarget{Season: 1, Episode: 1, BroadcastDate: "2024-01-15", AirDate: "2024-01-15"}, true},
	}
	covered := map[string]bool{}
	for _, row := range rows {
		covered[row.field] = true
		with := row.target
		without := with
		f := reflect.ValueOf(&without).Elem().FieldByName(row.field)
		if !f.IsValid() || f.IsZero() {
			t.Fatalf("%s: the row's target does not set the field", row.field)
		}
		f.Set(reflect.Zero(f.Type()))
		if got := heldFileFits(row.path, &with); got != row.want {
			t.Errorf("%s: heldFileFits(%q) = %t, want %t", row.field, row.path, got, row.want)
		}
		if got := heldFileFits(row.path, &without); got == row.want {
			t.Errorf("%s: heldFileFits(%q) without the field = %t: the field changes nothing", row.field, row.path, got)
		}
	}
	for field, class := range heldTargetFields {
		if class == heldVerified && !covered[field] {
			t.Errorf("verified field %s has no row", field)
		}
	}
}

// The last gate re-runs everything before the answer is accepted, with the
// caller's time and the link's freshness after the slowest part: a file
// refused while its link was asked, the caller's time ending in the last
// read, and the link crossing the refresh margin in it all turn the answer
// down. (The media-pause read is the gate's last read; the hook ends the
// caller's time or moves the clock there.)
func TestOpenHeldFinalGate(t *testing.T) {
	links := map[string]string{config.DebridRealDebrid: "/unrestrict/link", config.DebridAllDebrid: "/v4/link/unlock", config.DebridTorBox: "/torrents/requestdl"}
	ids := map[string]string{config.DebridRealDebrid: "1", config.DebridAllDebrid: "https://ad.invalid/l/1", config.DebridTorBox: "1", config.DebridDebridLink: "f1", config.DebridTorrin: heldPath, config.DebridOffcloud: "f1"}
	for _, fx := range heldFixtures() {
		t.Run(fx.kind+"/file refused during the link request", func(t *testing.T) {
			path, ok := links[fx.kind]
			if !ok {
				t.Skip(heldSkipLink)
			}
			var (
				s     *Service
				e     *entry
				state heldState
			)
			s, e, _ = heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), func(r *http.Request) bool {
				if r.URL.Path == path {
					e.api.writeAnswer(context.Background(), fileAnswerKey(testHash, heldPath, heldSize, ids[fx.kind]), learnedAnswer{verdict: answerBlockedFile}, e.api.now())
					// The refusal is the only change; the open adds none.
					// Its own slot is held here and returned when it ends.
					state = heldState(strings.Replace(string(heldSnapshot(s, e)), " slots 1/", " slots 0/", 1))
				}
				return false
			})
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
			caches := heldSeed(e.p)
			cachesBefore := caches()
			data, err := s.OpenHeld(t.Context(), rel, item)
			if !errors.Is(err, ErrHeldUnavailable) || !errors.Is(err, ErrBlockedFile) || data != nil {
				t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable and ErrBlockedFile", data, err)
			}
			if after := heldSnapshot(s, e); after != state {
				t.Errorf("state changed after the refusal was written:\n before %s\n after  %s", state, after)
			}
			if after := caches(); after != cachesBefore {
				t.Errorf("provider caches changed: before %s after %s", cachesBefore, after)
			}
		})
		t.Run(fx.kind+"/the caller's time ends in the last read", func(t *testing.T) {
			s, e, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
			c := &expiringContext{Context: t.Context(), done: make(chan struct{})}
			var once sync.Once
			s.mediaPaused = func(_, link string) error {
				if link != "" {
					once.Do(func() { close(c.done) })
				}
				return nil
			}
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
			caches := heldSeed(e.p)
			cachesBefore, before := caches(), heldSnapshot(s, e)
			data, err := s.OpenHeld(c, rel, item)
			if !errors.Is(err, ErrHeldUnavailable) || !errors.Is(err, context.DeadlineExceeded) || data != nil {
				t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable and the deadline", data, err)
			}
			if after := heldSnapshot(s, e); after != before {
				t.Errorf("state changed:\n before %s\n after  %s", before, after)
			}
			if after := caches(); after != cachesBefore {
				t.Errorf("provider caches changed: before %s after %s", cachesBefore, after)
			}
		})
		t.Run(fx.kind+"/the link crosses the margin in the last read", func(t *testing.T) {
			s, e, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
			var later atomic.Bool
			s.now = func() time.Time {
				if later.Load() {
					return obsTime.AddDate(10, 0, 0)
				}
				return obsTime
			}
			s.mediaPaused = func(_, link string) error {
				if link != "" {
					later.Store(true)
				}
				return nil
			}
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
			caches := heldSeed(e.p)
			cachesBefore, before := caches(), heldSnapshot(s, e)
			data, err := s.OpenHeld(t.Context(), rel, item)
			if !errors.Is(err, ErrHeldUnavailable) || !errors.Is(err, errHeldLinkStale) || data != nil {
				t.Fatalf("OpenHeld = %q, %v; want ErrHeldUnavailable and a stale link", data, err)
			}
			if after := heldSnapshot(s, e); after != before {
				t.Errorf("state changed:\n before %s\n after  %s", before, after)
			}
			if after := caches(); after != cachesBefore {
				t.Errorf("provider caches changed: before %s after %s", cachesBefore, after)
			}
		})
	}
}

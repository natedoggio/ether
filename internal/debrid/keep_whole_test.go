package debrid

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// wholeRow is one finished item of testHash as each kind lists it, and
// wholeList that kind's listing of rows.
func wholeRow(kind string) string {
	switch kind {
	case config.DebridRealDebrid:
		return `{"id":"1","hash":"` + testHash + `","status":"downloaded"}`
	case config.DebridAllDebrid:
		return `{"id":1,"hash":"` + testHash + `","statusCode":4}`
	case config.DebridTorBox:
		return tbRow("1", testHash, "cached")
	case config.DebridDebridLink:
		return `{"id":"1","hashString":"` + testHash + `","status":100,"downloadPercent":100}`
	case config.DebridOffcloud:
		return `{"requestId":"1","originalLink":"magnet:?xt=urn:btih:` + testHash + `","status":"downloaded"}`
	case config.DebridTorrin:
		return `{"id":"1","info_hash":"` + testHash + `","status":"complete"}`
	}
	return ""
}

func wholeList(kind, rows string) string {
	switch kind {
	case config.DebridAllDebrid:
		return `{"status":"success","data":{"magnets":` + rows + `}}`
	case config.DebridTorBox:
		return `{"success":true,"data":` + rows + `}`
	case config.DebridDebridLink:
		return `{"success":true,"value":` + rows + `}`
	}
	return rows
}

// Only an explicit array in a whole 200 answer says that something is not
// on the account, for every kind with a listing and every reader of it: the
// scheduled reading, the reading of all accounts and the matcher's
// inventory. Anything else shows at most what it holds, however often it is
// read.
func TestKeepAbsenceNeedsAWholeList(t *testing.T) {
	for _, kind := range obsListingKinds {
		row := wholeRow(kind)
		for _, tc := range []struct {
			name, rows string
			status     int
			whole      bool
			sighted    bool // the row it carries is still shown
		}{
			{"array", "[" + row + "]", 200, true, true},
			{"object", row, 200, false, kind == config.DebridAllDebrid},
			{"null", "null", 200, false, false},
			{"206", "[" + row + "]", 206, false, true},
			{"201", "[" + row + "]", 201, false, true},
			{"empty 206", "[]", 206, false, false},
			{"cut", "[" + row + ",", 200, false, false},
			{"a null row", "[" + row + ",null]", 200, false, kind != config.DebridAllDebrid && kind != config.DebridRealDebrid},
			{"a row without an id", "[" + row + ",{}]", 200, false, kind != config.DebridAllDebrid && kind != config.DebridRealDebrid},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				s, _ := obsService(t, []string{kind}, func(_ string, r *http.Request) (int, string) {
					if r.URL.Path == tbQueuePath {
						return 200, ""
					}
					return tc.status, wholeList(kind, tc.rows)
				})
				ctx := keepReadContext(t.Context())
				for read := range 2 {
					for name, o := range map[string]Observation{
						"scheduled": s.ObserveKeepAccount(ctx, "id-"+kind, obsClock),
						"accounts":  s.ObserveKeepAccounts(ctx, obsClock)[0],
					} {
						if o.CanProveAbsence() != (tc.whole && slices.Contains(obsAbsenceKinds, kind)) || (o.Coverage == CoverageComplete && o.Err == nil) != tc.whole {
							t.Errorf("read %d, %s: coverage %v err %v proves absence %t", read, name, o.Coverage, o.Err, o.CanProveAbsence())
						}
						if tc.sighted && (!o.CanShowPresence() || len(o.Rows) != 1) {
							t.Errorf("read %d, %s: the row it showed is lost: %v", read, name, o.Rows)
						}
					}
					// A list with a row it cannot read serves the matcher at once.
					served := tc.whole || strings.HasPrefix(tc.name, "a ")
					if inv := readInventories(s, ctx)[0]; (inv.Err == nil) != served {
						t.Errorf("read %d: the matcher's inventory: err %v", read, inv.Err)
					}
				}
			})
		}
	}
}

// The list and every later request of a scheduled reading share one time, and
// the reading says when it is up.
func TestKeepReadingTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := obsService(t, []string{config.DebridTorrin}, func(string, *http.Request) (int, string) {
			time.Sleep(keepWalkTimeout / 2)
			return 200, wholeList(config.DebridTorrin, "["+wholeRow(config.DebridTorrin)+"]")
		})
		o := s.ObserveKeepAccount(keepReadContext(t.Context()), "id-"+config.DebridTorrin, obsClock)
		if !o.Answered() || o.Over() {
			t.Fatalf("answered %v, over %v after half the time", o.Answered(), o.Over())
		}
		time.Sleep(keepWalkTimeout / 2)
		if !o.Over() {
			t.Error("not over when the time is up")
		}
	})
}

// TorBox's queue is a listing of its own, read by the account reading and
// by the lookup of one entry.
func TestKeepAbsenceNeedsAWholeQueue(t *testing.T) {
	entry := `{"id":9,"type":"torrent","hash":"` + testHash + `"}`
	for _, tc := range []struct {
		name, rows string
		status     int
		whole      bool
	}{
		{"array", "[" + entry + "]", 200, true}, {"object", entry, 200, false}, {"206", "[" + entry + "]", 206, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == tbQueuePath {
					return tc.status, wholeList(config.DebridTorBox, tc.rows)
				}
				return 200, ""
			})
			ctx := keepReadContext(t.Context())
			o := s.ObserveKeepAccounts(ctx, obsClock)[0]
			if o.QueueRead != tc.whole || len(o.Rows) != 1 {
				t.Errorf("queue read %t, rows %v", o.QueueRead, o.Rows)
			}
			if got := s.LookupKeepItem(ctx, "id-torbox", o.CredentialFP, ObservedQueue, "9"); (got.Answer == KeepPresent) != (tc.status == 200) {
				t.Errorf("the entry it shows: %+v", got) // an answer in part decides nothing, a listing keeps the row
			}
			if got := s.LookupKeepItem(ctx, "id-torbox", o.CredentialFP, ObservedQueue, "8"); IsKeepNotQueued(got.Err) != tc.whole || got.Answer != KeepUnknown {
				t.Errorf("an entry it does not show: %+v", got)
			}
		})
	}
}

// Keep reads the whole file list of an item or none of it: a file is picked
// by its place among the others, so a list with a part left out could name
// the wrong one.
func TestKeepFilesAreTheWholeList(t *testing.T) {
	type answers = map[string]lookupAnswer
	const id = "7"
	magnet := `{"id":7,"hash":"` + testHash + `","statusCode":4}`
	const adMagnetPath, adFilesPath = "GET /v4.1/magnet/status", "POST /v4/magnet/files"
	ad := func(magnets, files string) answers {
		return answers{adMagnetPath: {200, wholeList(config.DebridAllDebrid, magnets)},
			adFilesPath: {200, wholeList(config.DebridAllDebrid, `[{"id":"7","files":[`+files+`]}]`)}}
	}
	const adFile = `{"n":"Movie.mkv","s":99,"l":"redact"}`
	deep := adFile
	for range 18 {
		deep = `{"n":"d","e":[` + deep + `]}`
	}
	dlRow := func(id, hash string) string {
		return `{"id":"` + id + `","hashString":"` + hash + `","downloadPercent":100,"files":[{"name":"Movie.mkv","size":99}]}`
	}
	dl := func(rows ...string) answers {
		return answers{"GET /seedbox/list": {200, wholeList(config.DebridDebridLink, "["+strings.Join(rows, ",")+"]")}}
	}
	oc := func(files string) answers {
		return answers{"POST /cloud/status": {200, `{"status":"downloaded"}`}, "GET /cloud/explore/7": {200, files}}
	}
	whole := map[string]answers{
		config.DebridRealDebrid: {"GET /torrents/info/7": {200, `{"id":"7","hash":"` + testHash + `","status":"downloaded","files":[{"id":1,"path":"/Movie.mkv","bytes":99,"selected":1}],"links":["redact"]}`}},
		config.DebridAllDebrid:  ad(magnet, adFile),
		config.DebridTorBox:     {"GET " + tbListPath: {200, `{"success":true,"data":{"id":7,"hash":"` + testHash + `","download_finished":true,"download_present":true,"files":[{"id":8,"name":"Movie.mkv","size":99}]}}`}},
		config.DebridDebridLink: dl(dlRow(id, testHash)),
		config.DebridOffcloud:   oc(`[{"path":"Movie.mkv","size":99,"url":"redact"}]`),
		config.DebridTorrin:     {"GET " + torrinJobsPath + "/7": {200, `{"id":"7","info_hash":"` + testHash + `","status":"complete","stream_urls":[{"file_name":"Movie.mkv","size":99}]}`}},
	}
	type row struct {
		kind, name string
		answers    answers
		want       []KeepFile // nil: refused
	}
	movie, unlinked := KeepFile{"Movie.mkv", 99, true}, KeepFile{"Other.mkv", 98, false}
	rows := []row{
		{config.DebridAllDebrid, "one magnet in an array", ad("["+magnet+"]", adFile), []KeepFile{movie}},
		{config.DebridAllDebrid, "two magnets", ad("["+magnet+`,{"id":8,"hash":"`+testHash+`","statusCode":4}]`, adFile), nil},
		{config.DebridAllDebrid, "two rows of the magnet", ad("["+magnet+`,{"id":7,"hash":"`+testHash+`","statusCode":1}]`, adFile), nil},
		{config.DebridAllDebrid, "a node it cannot read", ad(magnet, adFile+`,{"n":"Other.mkv","s":"x","l":"redact"}`), nil},
		{config.DebridAllDebrid, "a node nested too deep", ad(magnet, adFile+","+deep), nil},
		{config.DebridAllDebrid, "a null hash beside the files", answers{adMagnetPath: {200, wholeList(config.DebridAllDebrid, magnet)},
			adFilesPath: {200, wholeList(config.DebridAllDebrid, `[{"id":"7","hash":null,"files":[`+adFile+`]}]`)}}, []KeepFile{movie}},
		{config.DebridAllDebrid, "another hash beside the files", answers{adMagnetPath: {200, wholeList(config.DebridAllDebrid, magnet)},
			adFilesPath: {200, wholeList(config.DebridAllDebrid, `[{"id":"7","hash":"`+strings.Repeat("cd", 20)+`","files":[`+adFile+`]}]`)}}, nil},
		{config.DebridAllDebrid, "a file without a link", ad(magnet, adFile+`,{"n":"Other.mkv","s":98}`), []KeepFile{movie, unlinked}},
		{config.DebridOffcloud, "a file without a link", oc(`[{"path":"Movie.mkv","size":99,"url":"redact"},{"path":"Other.mkv","size":98}]`), []KeepFile{movie, unlinked}},
		{config.DebridDebridLink, "another item beside it", dl(dlRow("8", testHash), dlRow(id, testHash)), []KeepFile{movie}},
		{config.DebridDebridLink, "two rows of the item", dl(dlRow(id, testHash), dlRow(id, strings.Repeat("cd", 20))), nil},
		{config.DebridDebridLink, "a row it cannot read, after", dl(dlRow(id, testHash), `{"id":7}`), nil},
		{config.DebridDebridLink, "a row it cannot read, before", dl(`{"id":7}`, dlRow(id, testHash)), nil},
		{config.DebridDebridLink, "null for the list", answers{"GET /seedbox/list": {200, wholeList(config.DebridDebridLink, "null")}}, nil},
		{config.DebridDebridLink, "a null row", dl(dlRow(id, testHash), "null"), nil},
		{config.DebridDebridLink, "a row without an id", dl(`{"hashString":"`+testHash+`"}`, dlRow(id, testHash)), nil},
	}
	for kind, a := range whole {
		rows = append(rows, row{kind, "whole", a, []KeepFile{movie}})
		for _, req := range slices.Sorted(maps.Keys(a)) {
			part := maps.Clone(a)
			part[req] = lookupAnswer{http.StatusPartialContent, a[req].body}
			rows = append(rows, row{kind, "206 to " + req, part, nil})
		}
	}
	for _, tc := range rows {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			info, _ := LookupKind(tc.kind)
			p, err := info.factory(config.DebridProvider{Kind: tc.kind, APIKey: testKey}, keepReadOptions(func(r *http.Request) (int, string) {
				a, ok := tc.answers[r.Method+" "+r.URL.Path]
				if !ok {
					t.Errorf("request %s %s", r.Method, r.URL.Path)
				}
				return a.status, a.body
			}))
			if err != nil {
				t.Fatal(err)
			}
			files, err := keepFiles(keepReadContext(t.Context()), p, testHash, id)
			if (err == nil) != (tc.want != nil) || !slices.Equal(files, tc.want) {
				t.Errorf("files %v err %v, want %v", files, err, tc.want)
			}
			if errors.Is(err, ErrGone) {
				t.Errorf("an answer it cannot read says the item is gone: %v", err)
			}
		})
	}
}

// An empty queue is said by an array in a whole 200 answer. Any other answer
// without an entry says nothing: not to the lookup of one entry, and not to
// the account reading, the matcher, to which the account is not read yet, or
// the lookup of a missing torrent.
func TestKeepEmptyQueueIsAnArray(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		whole      bool
	}{
		{"array", `{"success":true,"data":[]}`, 200, true},
		{"null data", `{"success":true,"data":null}`, 200, false},
		{"no data", `{"success":true}`, 200, false},
		{"null", `null`, 200, false},
		{"200 without a body", " ", 200, false},
		{"204", "", 204, false},
		{"206 without a body", "", 206, false},
		{"206", `{"success":true,"data":[]}`, 206, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == tbQueuePath {
					return tc.status, tc.body
				}
				return 200, ""
			})
			ctx := keepReadContext(t.Context())
			o := s.ObserveKeepAccount(ctx, "id-torbox", obsClock)
			if o.QueueRead != tc.whole || (o.Coverage == CoverageComplete && o.Err == nil) != tc.whole || (o.MissingLookup() != nil) != tc.whole {
				t.Errorf("queue read %t, coverage %v, err %v, a missing torrent is asked for %t", o.QueueRead, o.Coverage, o.Err, o.MissingLookup() != nil)
			}
			if inv := readInventories(s, ctx)[0]; (inv.Err == nil) != tc.whole {
				t.Errorf("the matcher's inventory: err %v", inv.Err)
			}
			if got := s.LookupKeepItem(ctx, "id-torbox", o.CredentialFP, ObservedQueue, "8"); IsKeepNotQueued(got.Err) != tc.whole || got.Answer != KeepUnknown || got.Err == nil {
				t.Errorf("an entry it does not show: %+v", got)
			}
		})
	}
}

// A lookup by id answered in part decides nothing: neither that the item is
// there nor that it is gone.
func TestKeepLookupInPart(t *testing.T) {
	// TorBox's queue: an entry it does not hold is "not queued" only when the
	// answer was the whole queue.
	const empty = `{"success":true,"data":[]}`
	for status, whole := range map[int]bool{200: true, 206: false} {
		t.Run(fmt.Sprint("queue ", status), func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridTorBox}, func(string, *http.Request) (int, string) { return status, empty })
			got := s.LookupKeepItem(keepReadContext(t.Context()), "id-torbox", s.entries[0].accountFP(), ObservedQueue, "8")
			if got.Answer != KeepUnknown || IsKeepNotQueued(got.Err) != whole || !whole && !errors.Is(got.Err, ErrListIncomplete) {
				t.Errorf("%+v, want not queued %t", got, whole)
			}
		})
	}
	for status, gone := range map[int]KeepAnswer{200: KeepGone, 206: KeepUnknown} {
		t.Run(fmt.Sprint("gone ", status), func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridAllDebrid}, func(string, *http.Request) (int, string) { return status, noSuchItem[config.DebridAllDebrid].body })
			got := s.LookupKeepItem(keepReadContext(t.Context()), "id-alldebrid", s.entries[0].accountFP(), ObservedTorrent, "1")
			if got.Answer != gone || got.Answer == KeepUnknown && got.Err == nil {
				t.Errorf("%+v, want %v", got, gone)
			}
		})
	}
	for kind, path := range map[string]string{
		config.DebridRealDebrid: "/torrents/info/1", config.DebridAllDebrid: "/v4.1/magnet/status", config.DebridTorBox: tbListPath,
		config.DebridOffcloud: "/cloud/status", config.DebridTorrin: torrinJobsPath + "/1",
	} {
		body := wholeRow(kind)
		switch kind {
		case config.DebridAllDebrid, config.DebridTorBox:
			body = wholeList(kind, body)
		case config.DebridOffcloud:
			body = `{"status":"downloaded"}`
		}
		for status, want := range map[int]KeepAnswer{200: KeepPresent, 206: KeepUnknown} {
			t.Run(fmt.Sprintf("%s present %d", kind, status), func(t *testing.T) {
				s, e, _ := lookupService(t, kind, map[string]lookupAnswer{path: {status, body}, "/cloud/history": {200, "[" + wholeRow(config.DebridOffcloud) + "]"}})
				got := s.LookupKeepItem(t.Context(), "id-"+kind, e.accountFP(), ObservedTorrent, "1")
				if got.Answer != want || got.Answer == KeepUnknown && got.Err == nil {
					t.Errorf("%+v, want %v", got, want)
				}
			})
		}
	}
}

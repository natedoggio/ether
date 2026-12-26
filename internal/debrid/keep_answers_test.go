package debrid

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// keepAnswer is one provider answer at one step of a Keep add, and what it
// says about the add. An answer Keep cannot read whole decides nothing: the
// add stays open and nothing is deleted.
type keepAnswer struct {
	step, name string
	answer     lookupAnswer
	want       KeepOutcome
}

const (
	stepUpload = "upload"
	stepItem   = "item"
	stepFiles  = "files"
	stepLink   = "link"
)

// keepAnswerPaths are the requests of each step. A provider that answers two
// steps at once has the second's rows at the first's path.
var keepAnswerPaths = map[string]map[string]string{
	config.DebridRealDebrid: {stepUpload: "/torrents/addMagnet", stepItem: "/torrents/info/77", stepFiles: "/torrents/info/77", stepLink: "/unrestrict/link"},
	config.DebridAllDebrid:  {stepUpload: "/v4/magnet/upload", stepItem: "item", stepFiles: "files", stepLink: "/v4/link/unlock"},
	config.DebridTorBox:     {stepUpload: "/torrents/createtorrent", stepItem: tbListPath, stepFiles: tbListPath, stepLink: "/torrents/requestdl"},
	config.DebridOffcloud:   {stepUpload: "/cloud", stepItem: "/cloud/status", stepFiles: "/cloud/explore/77"},
}

func keepAnswers(kind string) (rows []keepAnswer) {
	step, status := "", http.StatusOK
	add := func(name, body string, want KeepOutcome) {
		rows = append(rows, keepAnswer{step, name, lookupAnswer{status, body}, want})
	}
	with := func(code int, name, body string, want KeepOutcome) {
		rows = append(rows, keepAnswer{step, name, lookupAnswer{code, body}, want})
	}
	// each adds, for the rows of an array, what no array holds, before and
	// after a row that can be read. For an item's files and links, unlisted is
	// the outcome of a list with too few rows (none, or one row twice), and of
	// one with a row {}, a file without a name. Of a finished item what is no
	// list of files at all is no better than such a one: it is asked for again.
	each := func(name, good string, body func(string) string, unlisted ...KeepOutcome) {
		unread := KeepUncertain
		if step == stepFiles {
			unread = KeepPending
		}
		unlisted = append(unlisted, unread, unread)
		for _, odd := range oddRows {
			for place, list := range placed(good, odd) {
				want := unread
				if odd == good {
					want = unlisted[0]
				} else if odd == "{}" {
					want = unlisted[1]
				}
				add(name+": "+odd+" "+place, body(list), want)
			}
		}
		add(name+": []", body("[]"), unlisted[0])
		for _, none := range []string{"null", "{}", "7"} {
			add(name+": "+none, body(none), unread)
		}
	}
	hash, other := `"`+testHash+`"`, `"`+strings.Repeat("cd", 20)+`"`
	own := noSuchItem[kind]
	switch kind {
	case config.DebridRealDebrid:
		const video = `{"id":1,"path":"/Film.mkv","bytes":2000000000,"selected":1}`
		row := func(id, hash, state, files, links string) string {
			return `{"id":` + id + `,"hash":` + hash + `,"status":` + state + `,"files":` + files + `,"links":` + links + `}`
		}
		done := func(files, links string) string { return row(`"77"`, hash, `"downloaded"`, files, links) }
		good := done("["+video+"]", `["a"]`)

		step = stepUpload
		with(201, "whole", `{"id":"77"}`, KeepReady)
		with(201, "null", "null", KeepUncertain)
		with(201, "no id", `{}`, KeepUncertain)
		with(201, "an id of another type", `{"id":[]}`, KeepUncertain)
		with(206, "in part", `{"id":"77"}`, KeepUncertain)
		with(201, "longer than what is read", `{"id":"77"}`+strings.Repeat(" ", maxAPIResponse), KeepUncertain)
		with(404, "bare not found", "", KeepRejected) // whatever answered, no add was made
		with(451, "refused", `{"error":"infringing_file","error_code":35}`, KeepRejected)

		step = stepItem
		add("whole", good, KeepReady)
		add("null", "null", KeepUncertain)
		add("a list", "["+good+"]", KeepUncertain)
		add("no status", `{"id":"77","hash":`+hash+`,"files":[`+video+`],"links":["a"]}`, KeepUncertain)
		add("a status of another type", row(`"77"`, hash, "7", "["+video+"]", `["a"]`), KeepUncertain)
		add("a status it does not know", row(`"77"`, hash, `"new"`, "["+video+"]", `["a"]`), KeepUncertain)
		add("another id", row(`"78"`, hash, `"downloaded"`, "["+video+"]", `["a"]`), KeepUncertain)
		add("another hash", row(`"77"`, other, `"downloaded"`, "["+video+"]", `["a"]`), KeepUncertain)
		add("no hash", `{"id":"77","status":"downloaded","files":[`+video+`],"links":["a"]}`, KeepUncertain)
		with(206, "in part", good, KeepUncertain)
		with(206, "failed, in part", row(`"77"`, hash, `"dead"`, "[]", "[]"), KeepUncertain)
		with(404, "an error of another type", `{"error":7}`, KeepUncertain)
		with(451, "refused", `{"error":"infringing_file","error_code":35}`, KeepFailed)
		for _, state := range []string{"magnet_error", "error", "virus", "dead"} {
			for _, files := range []string{"[]", "null", "[null]"} {
				add("failed: "+state+", files "+files, row(`"77"`, hash, `"`+state+`"`, files, files), KeepFailed)
			}
		}
		add("moving, no files", row(`"77"`, hash, `"downloading"`, "null", "null"), KeepPending)
		waiting := func(files string) string {
			return row(`"77"`, hash, `"waiting_files_selection"`, files, "[]")
		}
		each("files to choose from", video, waiting, KeepFailed, KeepFailed) // its selection stops
		add("files to choose from: one without an id", waiting(`[{"path":"/Film.mkv","bytes":9}]`), KeepUncertain)
		add("files to choose from: no video", waiting(`[{"id":1,"path":"/Film.txt","bytes":9}]`), KeepFailed)

		step = stepFiles
		const second = `{"id":2,"path":"/Other.mkv","bytes":1000000000,"selected":1}`
		each("files", video, func(files string) string { return done(files, `["a"]`) }, KeepPending, KeepPending)
		each("links", `"x"`, func(links string) string { return done("["+video+","+second+"]", links) }, KeepPending) // two files never share one link
		add("one file without an id", done(`[`+video+`,{"path":"/Other.mkv","bytes":9,"selected":1}]`, `["a","b"]`), KeepPending)
		add("one link for two files", done("["+video+","+second+"]", `["a","a"]`), KeepPending)
		add("no file selected", done(`[{"id":1,"path":"/Film.mkv","bytes":9}]`, "[]"), KeepPending)
		add("no video", done(`[{"id":1,"path":"/Film.txt","bytes":9,"selected":1}]`, `["a"]`), KeepFailed)

		step = stepLink
		add("no link", `{"download":""}`, KeepUncertain)
		add("null", "null", KeepUncertain)
		with(206, "in part", `{"download":"https://cdn.example/film","filesize":2000000000}`, KeepUncertain)
		with(404, "no such link", `{"error":"unknown_ressource","error_code":7}`, KeepUncertain)
		with(451, "refused", `{"error":"infringing_file","error_code":35}`, KeepFailed)

	case config.DebridAllDebrid:
		const video = `{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film"}`
		magnets := func(list string) string { return `{"status":"success","data":{"magnets":` + list + `}}` }
		row := func(id, hash, code string) string {
			return `{"id":` + id + `,"hash":` + hash + `,"statusCode":` + code + `}`
		}
		refused := `{"status":"error","error":{"code":"MAGNET_INFRINGING_FILE","message":"blocked"}}`

		step = stepUpload
		sent := `{"id":77,"hash":` + hash + `,"ready":true}`
		add("whole", magnets("["+sent+"]"), KeepReady)
		each("magnets", sent, magnets)
		add("an id of another type", magnets(`[{"id":"x","hash":`+hash+`}]`), KeepUncertain)
		add("two magnets", magnets("["+sent+","+sent+"]"), KeepUncertain)
		add("another hash", magnets(`[{"id":77,"hash":`+other+`}]`), KeepUncertain)
		add("refused beside a null", magnets(`[{"error":{"code":"MAGNET_INFRINGING_FILE","message":"blocked"}},null]`), KeepUncertain)
		with(206, "in part", magnets("["+sent+"]"), KeepUncertain)
		with(404, "bare not found", "", KeepRejected)
		add("refused", refused, KeepRejected)
		add("refused, a row of another hash", magnets(`[{"hash":`+other+`,"error":{"code":"MAGNET_INFRINGING_FILE","message":"blocked"}}]`), KeepUncertain)
		add("refused in its row", magnets(`[{"error":{"code":"MAGNET_INFRINGING_FILE","message":"blocked"}}]`), KeepRejected)

		step = stepItem
		good := row("77", hash, "4")
		add("whole", magnets("["+good+"]"), KeepReady)
		add("whole, not in a list", magnets(good), KeepReady)
		each("magnets", good, magnets)
		add("two magnets", magnets("["+good+","+good+"]"), KeepUncertain)
		add("another id", magnets("["+row("78", hash, "4")+"]"), KeepUncertain)
		add("another hash", magnets("["+row("77", other, "4")+"]"), KeepUncertain)
		add("no status", magnets(`[{"id":77,"hash":`+hash+`}]`), KeepUncertain)
		for _, code := range []string{"-1", "16", `"new"`, "null"} {
			add("a status it does not know: "+code, magnets("["+row("77", hash, code)+"]"), KeepUncertain)
		}
		with(206, "in part", magnets("["+good+"]"), KeepUncertain)
		with(206, "failed, in part", magnets("["+row("77", hash, "11")+"]"), KeepUncertain)
		with(404, "its own answer, not found", own.body, KeepUncertain)
		add("another code that is no proof", `{"status":"error","error":{"code":"LINK_DOWN","message":"x"}}`, KeepUncertain)
		add("refused", refused, KeepFailed)
		for code := 5; code <= 15; code++ {
			for _, files := range []string{"", `,"files":[]`, `,"files":null`} {
				add(fmt.Sprintf("failed: %d%s", code, files), magnets(fmt.Sprintf(`[{"id":77,"hash":%s,"statusCode":%d%s}]`, hash, code, files)), KeepFailed)
			}
		}
		add("moving, no files", magnets(`[{"id":77,"hash":`+hash+`,"statusCode":1,"files":null}]`), KeepPending)

		step = stepFiles
		files := func(list string) string { return magnets(`[{"id":"77","files":` + list + `}]`) }
		each("files", video, files, KeepPending, KeepPending)
		each("a folder's files", video, func(list string) string { return files(`[{"n":"d","e":` + list + `}]`) }, KeepPending, KeepPending)
		each("magnets", `{"id":"77","files":[`+video+`]}`, magnets, KeepPending)
		add("another magnet", magnets(`[{"id":"78","files":[`+video+`]}]`), KeepPending)
		add("no link", files(`[{"n":"Film.mkv","s":2000000000}]`), KeepPending)
		add("a node with neither", files(`[`+video+`,{"n":"d"}]`), KeepPending)
		add("a file that holds nodes", files(`[{"n":"Film.mkv","l":"a","e":[`+video+`]}]`), KeepPending)
		add("a file with an empty list, spaced", files(`[{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film","e":[ ]}]`), KeepReady)
		add("a file with an empty list", files(`[{"n":"Film.mkv","s":2000000000,"l":"https://alldebrid.com/f/film","e":[]}]`), KeepReady)
		add("a file of 0 bytes", files(`[`+video+`,{"n":"empty.txt","s":0,"e":null}]`), KeepReady)
		add("a folder", files(`[{"n":"d","e":[`+video+`]}]`), KeepReady)
		with(206, "in part", files("["+video+"]"), KeepUncertain)
		with(404, "bare not found", "", KeepUncertain)
		add("its own answer", own.body, KeepFailed)
		add("refused", refused, KeepFailed)
		add("no video", files(`[{"n":"Film.txt","s":20,"l":"a"}]`), KeepFailed)

		step = stepLink
		add("null", `{"status":"success","data":null}`, KeepUncertain)
		with(206, "in part", `{"status":"success","data":{"link":"https://cdn.example/film","filesize":2000000000}}`, KeepUncertain)
		add("down", `{"status":"error","error":{"code":"LINK_DOWN","message":"x"}}`, KeepUncertain)
		add("refused", `{"status":"error","error":{"code":"LINK_INFRINGING_FILE","message":"x"}}`, KeepFailed)

	case config.DebridTorBox:
		const video = `{"id":1,"name":"Film.mkv","size":2000000000}`
		data := func(v string) string { return `{"success":true,"data":` + v + `}` }
		row := func(id, hash, state string, done bool, files string) string {
			return data(fmt.Sprintf(`{"id":%s,"hash":%s,"download_state":%s,"download_present":%t,"download_finished":%t,"files":%s}`, id, hash, state, done, done, files))
		}
		good := row("77", hash, `"cached"`, true, "["+video+"]")

		step = stepUpload
		add("whole", data(`{"torrent_id":77}`), KeepReady)
		add("null", data("null"), KeepUncertain)
		add("no id", data(`{}`), KeepUncertain)
		add("an id of another type", data(`{"torrent_id":[]}`), KeepUncertain)
		add("an id that is none", data(`{"torrent_id":7.5}`), KeepUncertain)
		add("another hash", data(`{"torrent_id":77,"hash":`+other+`}`), KeepUncertain)
		with(206, "in part", data(`{"torrent_id":77}`), KeepUncertain)
		with(404, "bare not found", "", KeepRejected)
		add("refused", `{"success":false,"error":"DOWNLOAD_TOO_LARGE","detail":"too large for this plan"}`, KeepRejected)

		step = stepItem
		add("whole", good, KeepReady)
		add("null", data("null"), KeepUncertain)
		add("a list", data("[]"), KeepUncertain)
		add("no state", data(`{"id":77,"hash":`+hash+`,"files":[`+video+`]}`), KeepUncertain)
		add("a state of another type", row("77", hash, "7", true, "["+video+"]"), KeepUncertain)
		add("a state it does not know", row("77", hash, `"new"`, false, "["+video+"]"), KeepUncertain)
		add("another id", row("78", hash, `"cached"`, true, "["+video+"]"), KeepUncertain)
		add("another hash", row("77", other, `"cached"`, true, "["+video+"]"), KeepUncertain)
		with(206, "in part", good, KeepUncertain)
		with(206, "failed, in part", row("77", hash, `"error"`, false, "null"), KeepUncertain)
		add("refused", `{"success":false,"error":"DOWNLOAD_TOO_LARGE","detail":"too large for this plan"}`, KeepFailed)
		for _, state := range []string{"error", "failed", "failed (uploading)", "failed (encrypted)", "Failed (no seeds)", "missingFiles", "expired", "reported missing", "cancelled"} {
			for _, files := range []string{"[]", "null", "[null]"} {
				add("failed: "+state+", files "+files, row("77", hash, `"`+state+`"`, false, files), KeepFailed)
			}
		}
		for _, state := range []string{"downloading", "stalled (no seeds)", "metaDL", "queued", "paused", "checkingResumeData"} {
			add("moving: "+state+", files null", row("77", hash, `"`+state+`"`, false, "null"), KeepPending)
		}

		step = stepFiles
		each("files", video, func(files string) string { return row("77", hash, `"cached"`, true, files) }, KeepPending, KeepPending)
		add("no video", row("77", hash, `"cached"`, true, `[{"id":1,"name":"Film.txt","size":20}]`), KeepFailed)

		add("only an archive", row("77", hash, `"cached"`, true, `[{"id":1,"name":"Film.zip","size":2000000000,"zipped":true}]`), KeepFailed)
		add("only an archive, named as a video", row("77", hash, `"cached"`, true, `[{"id":1,"name":"Film.mkv","size":2000000000,"zipped":true}]`), KeepFailed)
		add("an archive beside the video", row("77", hash, `"cached"`, true, `[{"id":2,"name":"More.zip","size":9,"zipped":true},`+video+`]`), KeepReady)
		for _, state := range []string{"failed (uploading)", "Failed (no seeds)", "stalled (no seeds)"} {
			add("the files are there: "+state, row("77", hash, `"`+state+`"`, true, "["+video+"]"), KeepReady)
		}

		step = stepLink
		add("null", data("null"), KeepUncertain)
		with(206, "in part", data(`"https://cdn.example/film"`), KeepUncertain)
		with(404, "no such item", own.body, KeepUncertain)

	case config.DebridOffcloud:
		const video = `{"id":"1","path":"Film.mkv","size":2000000000,"url":"https://cdn.example/film"}`
		link := func(of string) string { return `"originalLink":"magnet:?dn=x&xt=urn:btih:` + of + `"` }
		mine := link(testHash)
		step = stepUpload
		add("whole", `{"requestId":"77",`+mine+`}`, KeepReady)
		add("whole, the hash in upper case", `{"requestId":"77",`+link(strings.ToUpper(testHash))+`}`, KeepReady)
		add("whole, with a status it does not know", `{"requestId":"77","status":"new",`+mine+`}`, KeepReady)
		// A final state in the answer itself is the add's end: it is not asked
		// for again (the item below says "downloaded").
		for _, state := range []string{"error", "failed", "canceled"} {
			add("failed: "+state, `{"requestId":"77","status":"`+state+`",`+mine+`}`, KeepFailed)
			add("failed, another torrent: "+state, `{"requestId":"77","status":"`+state+`",`+link(strings.Repeat("cd", 20))+`}`, KeepUncertain)
		}
		add("stalled", `{"requestId":"77","status":"stalled",`+mine+`}`, KeepReady) // no end: read again
		// Only this answer and the history name the item's torrent.
		add("another torrent", `{"requestId":"77",`+link(strings.Repeat("cd", 20))+`}`, KeepUncertain)
		add("no torrent", `{"requestId":"77"}`, KeepUncertain)
		add("a link without one", `{"requestId":"77","originalLink":"https://offcloud.example/x"}`, KeepUncertain)
		add("null", "null", KeepUncertain)
		add("no id", `{`+mine+`}`, KeepUncertain)
		add("an id of another type", `{"requestId":7,`+mine+`}`, KeepUncertain)
		with(206, "in part", `{"requestId":"77",`+mine+`}`, KeepUncertain)
		with(404, "bare not found", "", KeepRejected)
		add("refused", `{"error":"blocked (dmca)"}`, KeepRejected)
		for _, words := range []string{"File size exceeds the maximum", "Your cloud storage is full", "You have reached the limit of active downloads", "Invalid magnet link"} {
			add("refused: "+words, `{"error":"`+words+`"}`, KeepRejected)
		}
		add("words it does not know", `{"error":"Something went wrong"}`, KeepUncertain)
		with(500, "words it knows on a server error", `{"error":"Your cloud storage is full"}`, KeepUncertain)

		step = stepItem
		add("whole", `{"status":"downloaded"}`, KeepReady)
		add("null", "null", KeepUncertain)
		add("no status", `{}`, KeepUncertain)
		add("a status of another type", `{"status":7}`, KeepUncertain)
		add("a status it does not know", `{"status":"new"}`, KeepUncertain)
		add("another id", `{"requestId":"78","status":"downloaded"}`, KeepUncertain)
		add("words for not found", `{"error":"request not found"}`, KeepUncertain)
		add("its own words, not with a 404", own.body, KeepUncertain)
		with(404, "a page", "<html>Transfer not found</html>", KeepUncertain)
		with(404, "other words", `{"error":"request not found"}`, KeepUncertain)
		with(404, "its own words and more", `{"error":"Transfer not found on this server"}`, KeepUncertain)
		with(404, "its own words, and the plan", `{"error":"Transfer not found","not_available":"cloud"}`, KeepUncertain)
		with(206, "in part", `{"status":"downloaded"}`, KeepUncertain)
		with(206, "failed, in part", `{"status":"error"}`, KeepUncertain)
		add("refused", `{"error":"blocked (dmca)"}`, KeepFailed)
		for _, state := range []string{"error", "failed", "canceled"} {
			for _, files := range []string{"", `,"files":[]`, `,"files":null`} {
				add("failed: "+state+files, `{"status":"`+state+`"`+files+`}`, KeepFailed)
			}
		}
		add("moving, no files", `{"status":"downloading","files":null}`, KeepPending)
		add("stalled", `{"status":"stalled"}`, KeepPending)

		step = stepFiles
		each("files", video, func(files string) string { return files }, KeepPending, KeepPending)
		each("wrapped files", video, func(files string) string { return `{"files":` + files + `}` }, KeepPending, KeepPending)
		add("no link", `[{"path":"Film.mkv","size":2000000000}]`, KeepPending)
		add("links alone", `["https://cdn.example/film/Film.mkv"]`, KeepPending) // the list's plain form: no paths, no sizes
		with(206, "in part", "["+video+"]", KeepUncertain)
		with(404, "bare not found", "", KeepUncertain)
		with(404, "the words for no such item", own.body, KeepUncertain) // its status was read before
		add("no video", `[{"id":"1","path":"Film.txt","size":20,"url":"a"}]`, KeepFailed)
	}
	step = stepItem
	with(404, "bare not found", "", KeepUncertain)
	with(404, "not found, an empty object", "{}", KeepUncertain)
	if own.body != "" {
		want := KeepFailed
		if kind == config.DebridTorBox {
			want = KeepPending // a torrent just added may not be listed yet
		}
		with(own.status, "its own answer that there is none", own.body, want)
		with(206, "its own answer, in part", own.body, KeepUncertain)
	}
	return rows
}

// The whole table: every answer at every step, for an add that may download
// and for one of cached content only, with the removal of uncached adds on.
func TestKeepAnswers(t *testing.T) {
	for _, kind := range keepAdding {
		for _, tc := range keepAnswers(kind) {
			for _, download := range []bool{true, false} {
				if !download && tc.want == KeepPending && tc.step != stepFiles {
					continue // an uncached trial: its own rule
				}
				t.Run(fmt.Sprintf("%s/%s/%s/download=%t", kind, tc.step, tc.name, download), func(t *testing.T) {
					keepWaitForClaims(t)
					trialWaits(t, nil)
					f := newLifecycle(t, kind, "cleanup") // RemoveUncached
					s := keepAll(f.service(store.OpenTest(t), nil))
					f.state.Store("ready")
					f.cached.Store(true)
					path := keepAnswerPaths[kind][tc.step]
					f.magnets.Store(path, tc.answer)
					if kind == config.DebridOffcloud && tc.step == stepItem {
						f.magnets.Store("/cloud/explore/77", lookupAnswer{404, `{"error":"Transfer not found"}`}) // when it says so of the item
						if tc.want == KeepReady {
							f.magnets.Delete("/cloud/explore/77")
						}
					}
					r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: download}))
					flushClaims(t, s.claims)
					s.cleanups.Wait()
					item := "77"
					if tc.step == stepUpload && (tc.want == KeepUncertain || tc.want == KeepRejected) {
						item = ""
					}
					if r.Outcome != tc.want || (err == nil) != (tc.want == KeepReady) || r.ItemID != item || !r.Sent || f.adds.Load() != 1 {
						t.Fatalf("outcome %v (want %v), item %q (want %q), sent %d: %v", r.Outcome, tc.want, r.ItemID, item, f.adds.Load(), err)
					}
					// Another account may get done what this one calls failed, but
					// for a torrent too large (AllDebrid's 8).
					failed := strings.HasPrefix(tc.name, "failed: ") && !(kind == config.DebridAllDebrid && strings.HasPrefix(tc.name, "failed: 8"))
					if r.ItemFailed != failed {
						t.Errorf("the item failed there: %v, want %v: %v", r.ItemFailed, failed, err)
					}
					if tc.want != KeepFailed && f.removes.Load() != 0 {
						t.Errorf("%d deletes", f.removes.Load())
					}
				})
			}
		}
	}
}

// The account listing: a row that names its item and hash is a sighting
// whatever its state says, so its hash is uncertain and never added again; a
// row that names neither, or an answer in part, leaves the listing incomplete.
// Everything else on the account stays readable.
func TestKeepAnswersInAListing(t *testing.T) {
	other := strings.Repeat("cd", 20)
	odd := map[string]string{ // the row of the other hash, with %s its state
		config.DebridRealDebrid: `{"id":"2","hash":"` + other + `","status":%s}`,
		config.DebridAllDebrid:  `{"id":2,"hash":"` + other + `","statusCode":%s}`,
		config.DebridTorBox:     `{"id":2,"hash":"` + other + `","download_state":%s,"files":null}`,
		config.DebridDebridLink: `{"id":"2","hashString":"` + other + `","status":%s}`,
		config.DebridOffcloud:   `{"requestId":"2","originalLink":"magnet:?xt=urn:btih:` + other + `","status":%s}`,
		config.DebridTorrin:     `{"id":"2","info_hash":"` + other + `","status":%s}`,
	}
	for _, kind := range obsListingKinds {
		type listing struct {
			name, rows string
			status     int
			whole      bool
			state      ObservedState
		}
		unread := `"new"`
		if kind == config.DebridDebridLink {
			unread = `"x"`
		}
		rows := []listing{
			{"a state of another type", fmt.Sprintf(odd[kind], "{}"), 200, true, ObservedUnknown},
			{"a state it does not know", fmt.Sprintf(odd[kind], unread), 200, true, ObservedUnknown},
			{"null", "null", 200, false, 0},
			{"in part", fmt.Sprintf(odd[kind], unread), 206, false, ObservedUnknown},
		}
		if kind == config.DebridTorBox {
			rows = append(rows, listing{"downloading, files null", fmt.Sprintf(odd[kind], `"downloading"`), 200, true, ObservedTransfer},
				listing{"failed, with its reason", fmt.Sprintf(odd[kind], `"failed (encrypted)"`), 200, true, ObservedFailed})
		}
		for _, none := range []string{"null", "{}", "7"} {
			t.Run(kind+"/"+none+" for the list", func(t *testing.T) {
				s, _ := obsService(t, []string{kind}, func(_ string, r *http.Request) (int, string) {
					if r.URL.Path == tbQueuePath {
						return 200, ""
					}
					return 200, wholeList(kind, none)
				})
				if o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]; o.CanProveAbsence() || o.Coverage == CoverageComplete && o.Err == nil {
					t.Errorf("coverage %v, err %v", o.Coverage, o.Err)
				}
			})
		}
		for _, l := range rows {
			for place, list := range placed(wholeRow(kind), l.rows) {
				t.Run(kind+"/"+l.name+" "+place, func(t *testing.T) {
					s, _ := obsService(t, []string{kind}, func(_ string, r *http.Request) (int, string) {
						if r.URL.Path == tbQueuePath {
							return 200, ""
						}
						return l.status, wholeList(kind, list)
					})
					o := s.ObserveKeepAccounts(keepReadContext(t.Context()), obsClock)[0]
					found := map[string]ObservedState{}
					for _, r := range o.Rows {
						found[r.Hash] = r.State
					}
					if len(o.Rows) != 1+boolInt(l.name != "null") || found[testHash] != ObservedFinished || found[other] != l.state {
						t.Errorf("rows %+v, err %v", o.Rows, o.Err)
					}
					if (o.Coverage == CoverageComplete && o.Err == nil) != l.whole || !l.whole && o.CanProveAbsence() {
						t.Errorf("coverage %v, absence %t, err %v", o.Coverage, o.CanProveAbsence(), o.Err)
					}
					if inv := o.inventory(); (len(inv.Items[other]) == 1) != (l.name != "null" && l.state != ObservedFailed) || len(inv.Items[testHash]) != 1 || len(inv.Uncertain) != 0 {
						t.Errorf("items %v, uncertain %v", inv.Items, inv.Uncertain)
					}
				})
			}
		}
	}
}

// Once the item was read as finished, a refused link says nothing about the
// item: it is neither gone nor failed, and nothing is added again.
func TestKeepRefusedLinkIsNotGone(t *testing.T) {
	for kind, answer := range map[string]lookupAnswer{
		config.DebridRealDebrid: {404, `{"error":"unknown_ressource","error_code":7}`},
		config.DebridAllDebrid:  {200, `{"status":"error","error":{"code":"LINK_DOWN","message":"x"}}`},
		config.DebridTorBox:     noSuchItem[config.DebridTorBox],
	} {
		t.Run(kind, func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			s := keepAll(f.service(store.OpenTest(t), nil))
			f.magnets.Store(keepAnswerPaths[kind][stepLink], answer)
			_, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
			if !errors.Is(err, errKeepLinkRefused) || errors.Is(err, ErrGone) || f.adds.Load() != 1 {
				t.Errorf("%d adds: %v", f.adds.Load(), err)
			}
			// Play reads the same answer as before.
			play := newLifecycle(t, kind, "ready")
			play.magnets.Store(keepAnswerPaths[kind][stepLink], answer)
			if err := play.run(core.WithExplicitPlay(t.Context()), play.service(nil, nil)); !errors.Is(err, ErrGone) {
				t.Errorf("Play: %v", err)
			}
		})
	}
}

// An item that Ether still has in memory, or in the row the servers share, and
// that is gone from the account is added once more on the provider's own answer.
// Any other answer leaves it: nothing is sent, however old the row is.
func TestKeepAddsAnItemThatIsGone(t *testing.T) {
	kind := config.DebridOffcloud
	for _, remote := range []bool{false, true} {
		for _, age := range []time.Duration{time.Hour, 30 * 24 * time.Hour} {
			for _, own := range []bool{true, false} {
				t.Run(fmt.Sprintf("cluster %t, after %v, own answer %t", remote, age, own), func(t *testing.T) {
					f := newLifecycle(t, kind, "ready")
					f.cached.Store(true)
					a, b := f.nodes(remote)
					keepAll(a)
					keepAll(b)
					add := func(s *Service) (KeepOutcome, error) {
						r, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
						return r.Outcome, err
					}
					if got, err := add(a); got != KeepReady || f.adds.Load() != 1 {
						t.Fatalf("%v, %d adds: %v", got, f.adds.Load(), err)
					}
					f.clock.add(age)
					answer := lookupAnswer{404, ""}
					if own {
						answer = noSuchItem[kind]
					}
					status, files := keepAnswerPaths[kind][stepItem], keepAnswerPaths[kind][stepFiles]
					f.magnets.Store(status, answer)
					f.magnets.Store(files, answer)
					back := func() {
						if f.adds.Load() > 1 {
							f.magnets.Delete(status) // the item of the second add
							f.magnets.Delete(files)
						}
					}
					f.hold.Store(&back)
					got, err := add(b)
					want, adds := KeepReady, int64(2)
					if !own {
						want, adds = KeepUnsent, 1
					}
					if got != want || int64(f.adds.Load()) != adds {
						t.Errorf("%v, %d adds: %v", got, f.adds.Load(), err)
					}
				})
			}
		}
	}
}

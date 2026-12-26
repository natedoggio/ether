package debrid

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// heldRows is the row list of an answer that names the item in a list.
func heldRows(t *testing.T, kind string, a lookupAnswer) string {
	t.Helper()
	var env struct {
		Data struct {
			Magnets json.RawMessage `json:"magnets"`
		} `json:"data"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal([]byte(a.body), &env); err != nil {
		t.Fatal(err)
	}
	raw := string(env.Data.Magnets)
	if kind == config.DebridDebridLink {
		raw = string(env.Value)
	}
	if raw[0] == '[' {
		raw = raw[1 : len(raw)-1]
	}
	return raw
}

// adFileList is the file list of AllDebrid's file answer.
func adFileList(t *testing.T, body string) string {
	t.Helper()
	var a struct {
		Data struct {
			Magnets []struct{ Files json.RawMessage }
		}
	}
	if err := json.Unmarshal([]byte(body), &a); err != nil || len(a.Data.Magnets) != 1 {
		t.Fatalf("%v in %s", err, body)
	}
	return string(a.Data.Magnets[0].Files)
}

// A recorded item opens only from whole answers, all of whose rows were
// read. An answer in part, one that cannot be read, or two rows for the
// item open nothing, and they say nothing about the item either: not that
// it is gone, nor that its file is, which a kept title would be marked with.
func TestOpenHeldNeedsWholeAnswers(t *testing.T) {
	type row struct {
		name   string
		req    string // the request answered differently
		answer lookupAnswer
		ok     bool
	}
	const adItem, adFiles, dlItem, tbItem, tbLink = "GET /v4.1/magnet/status", "POST /v4/magnet/files", "GET /seedbox/list", "GET /torrents/mylist", "GET /torrents/requestdl"
	for _, fx := range heldFixtures() {
		good := fx.answers(heldScenario("ready"), "ready")
		rows := []row{{name: "whole", ok: true}}
		for _, req := range slices.Sorted(maps.Keys(good)) {
			rows = append(rows,
				row{name: "206 to " + req, req: req, answer: lookupAnswer{http.StatusPartialContent, good[req].body}},
				row{name: "an empty body to " + req, req: req, answer: lookupAnswer{200, " "}},
				row{name: "a page to " + req, req: req, answer: lookupAnswer{200, "<html>"}},
				row{name: "another shape to " + req, req: req, answer: lookupAnswer{200, map[string]string{
					config.DebridRealDebrid: `[]`, config.DebridAllDebrid: `{"status":"success","data":{"magnets":"x"}}`,
					config.DebridTorBox: `{"success":true,"data":[]}`, config.DebridDebridLink: `{"success":true,"value":{}}`, config.DebridTorrin: `[]`, config.DebridOffcloud: `[]`,
				}[fx.kind]}})
		}
		// What a partial answer says against the item is not known either.
		for _, sc := range []string{"gone", "downloading", "file not in item", "other hash"} {
			for req, a := range fx.answers(heldScenario(sc), sc) {
				if a.body != good[req].body && a.body != "" {
					rows = append(rows, row{name: sc + " in a 206 to " + req, req: req, answer: lookupAnswer{http.StatusPartialContent, a.body}})
				}
			}
		}
		item := ""
		switch fx.kind {
		case config.DebridRealDebrid:
			rows = append(rows, row{name: "no link", req: "POST /unrestrict/link", answer: lookupAnswer{200, `{"download":""}`}})
		case config.DebridAllDebrid:
			item = adItem
			rows = append(rows,
				row{name: "no magnet", req: adItem, answer: lookupAnswer{200, wholeList(fx.kind, "[]")}},
				row{name: "no hash beside the files", req: adFiles, ok: true, answer: lookupAnswer{200, wholeList(fx.kind, `[{"id":"7","hash":null,"files":`+adFileList(t, good[adFiles].body)+`}]`)}},
				row{name: "files of no magnet", req: adFiles, answer: lookupAnswer{200, wholeList(fx.kind, "[]")}},
				row{name: "no file list", req: adFiles, answer: lookupAnswer{200, wholeList(fx.kind, `[{"id":"7","hash":"`+testHash+`"}]`)}})
		case config.DebridDebridLink:
			item = dlItem
			rows = append(rows,
				row{name: "null for the list", req: dlItem, answer: lookupAnswer{200, wholeList(fx.kind, "null")}},
				row{name: "no file list", req: dlItem, answer: lookupAnswer{200, wholeList(fx.kind, `[{"id":"7","hashString":"`+testHash+`","status":100,"downloadPercent":100}]`)}})
		case config.DebridTorBox:
			rows = append(rows,
				row{name: "null for the item", req: tbItem, answer: lookupAnswer{200, `{"success":true,"data":null}`}},
				row{name: "no file list", req: tbItem, answer: lookupAnswer{200, `{"success":true,"data":{"id":7,"hash":"` + testHash + `","download_state":"cached","download_present":true,"download_finished":true}}`}},
				row{name: "null for the link", req: tbLink, answer: lookupAnswer{200, `{"success":true,"data":null}`}})
		case config.DebridTorrin:
			rows = append(rows, row{name: "no file list", req: "GET " + torrinJobsPath + "/7", answer: lookupAnswer{200, `{"id":"7","info_hash":"` + testHash + `","status":"complete"}`}})
		case config.DebridOffcloud:
			const files = "GET /cloud/explore/7"
			rows = append(rows,
				row{name: "links alone", req: files, answer: lookupAnswer{200, `["https://cdn.oc.invalid/Show.S01E01.mkv"]`}},
				row{name: "the files in an object", req: files, ok: true, answer: lookupAnswer{200, `{"files":` + good[files].body + `}`}},
				row{name: "the words for no such item, about its files", req: files, answer: lookupAnswer{404, `{"error":"Transfer not found"}`}})
		}
		if item != "" {
			ready := heldRows(t, fx.kind, good[item])
			other := func(sc string) string { return heldRows(t, fx.kind, fx.answers(heldScenario(sc), sc)[item]) }
			for name, list := range map[string]string{
				"twice, not finished after":    ready + "," + other("downloading"),
				"twice, not finished before":   other("downloading") + "," + ready,
				"twice, another hash after":    ready + "," + other("other hash"),
				"twice, another hash before":   other("other hash") + "," + ready,
				"twice, the same":              ready + "," + ready,
				"a row it cannot read after":   ready + `,"x"`,
				"a row it cannot read before":  `"x",` + ready,
				"a null row":                   ready + ",null",
				"a row that names no id after": ready + ",{}",
			} {
				rows = append(rows, row{name: name, req: item, answer: lookupAnswer{200, wholeList(fx.kind, "["+list+"]")}})
			}
		}
		for _, tc := range rows {
			t.Run(fx.kind+"/"+tc.name, func(t *testing.T) {
				a := maps.Clone(good)
				if tc.req != "" {
					a[tc.req] = tc.answer
				}
				s, e, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), a, nil)
				rel, held := heldRelease()
				held.ProviderID, held.CredentialFP = e.config().ID, e.accountFP()
				_, err := s.OpenHeld(t.Context(), rel, held)
				if tc.ok {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if !errors.Is(err, ErrHeldUnavailable) {
					t.Fatalf("opened: %v", err)
				}
				if got := HeldOpenReason(err); got != "unavailable" || HeldItemGone(err) {
					t.Errorf("reason %q, gone %t: %v", got, HeldItemGone(err), err)
				}
			})
		}
	}
}

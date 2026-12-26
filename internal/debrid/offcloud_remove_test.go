package debrid

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// Offcloud's answer to a removal is not documented, so for Keep the item's own
// id says whether it is gone. A removal that never left asks nothing.
func TestOffcloudRemovalIsConfirmed(t *testing.T) {
	const ask, files, there = "POST /cloud/status", "GET /cloud/explore/7", `{"status":"downloaded","requestId":"7"}`
	for name, tc := range map[string]struct {
		remove, status lookupAnswer
		removed, asked bool
	}{
		"removed":                    {lookupAnswer{200, `{"success":true}`}, noSuchItem[config.DebridOffcloud], true, true},
		"removed, an empty answer":   {lookupAnswer{200, ``}, noSuchItem[config.DebridOffcloud], true, true},
		"removed before":             {lookupAnswer{500, `{}`}, noSuchItem[config.DebridOffcloud], true, true},
		"not found":                  {lookupAnswer{404, `{"error":"not found"}`}, noSuchItem[config.DebridOffcloud], true, true},
		"still there":                {lookupAnswer{200, `{"success":true}`}, lookupAnswer{200, there}, false, true},
		"not found, and there":       {lookupAnswer{404, `{"error":"not found"}`}, lookupAnswer{200, there}, false, true},
		"other words about the item": {lookupAnswer{200, `{"success":true}`}, lookupAnswer{404, `{"error":"No such transfer"}`}, false, true},
		"a state with the key in it": {lookupAnswer{200, `{"success":true}`}, lookupAnswer{200, `{"status":"` + testKey + `"}`}, false, true},
		"no answer about the item":   {lookupAnswer{200, `{"success":true}`}, lookupAnswer{502, `x`}, false, true},
		"the login refused":          {lookupAnswer{401, `{"error":"NOAUTH"}`}, noSuchItem[config.DebridOffcloud], false, false},
		"asked to slow down":         {lookupAnswer{429, `{}`}, noSuchItem[config.DebridOffcloud], false, false},
	} {
		t.Run(name, func(t *testing.T) {
			var sent []string
			opts := keepReadOptions(func(r *http.Request) (int, string) {
				sent = append(sent, r.Method+" "+r.URL.Path)
				a := tc.remove
				if r.URL.Path != "/cloud/remove/7" {
					a = tc.status
				}
				return a.status, a.body
			})
			err := newOffcloud(testKey, opts).Remove(keepReadContext(t.Context()), "7")
			want := []string{"GET /cloud/remove/7"}
			if tc.asked {
				want = append(want, ask)
			}
			if tc.removed {
				want = append(want, files)
			}
			if err != nil && strings.Contains(err.Error(), testKey) {
				t.Errorf("the key in %v", err)
			}
			if (err == nil) != tc.removed || errors.Is(err, ErrGone) || !slices.Equal(sent, want) {
				t.Errorf("sent %s: %v", strings.Join(sent, ", "), err)
			}
		})
	}
}

// A Play's removal is the one request it always was, and its answer counts.
func TestOffcloudRemovalOfAPlay(t *testing.T) {
	var sent []string
	opts := keepReadOptions(func(r *http.Request) (int, string) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, r.Method+" "+r.URL.Path+" "+string(body))
		return 200, `{"success":true}`
	})
	if err := newOffcloud(testKey, opts).Remove(t.Context(), "7"); err != nil || !slices.Equal(sent, []string{`POST /cloud/remove {"requestIds":["7"]}`}) {
		t.Errorf("sent %v: %v", sent, err)
	}
}

package debrid

import (
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// Offcloud's history forgets old items, so it never says that one is gone: a
// recorded item that it does not name is asked for by its id. Gone is one
// wording alone, and any other leaves it open.
func TestOffcloudMissingItemIsAskedFor(t *testing.T) {
	for name, tc := range map[string]struct {
		history, status string
		code            int
		want            KeepAnswer
		asked           bool // the history was read whole
	}{
		"it is there":        {`[]`, `{"status":"downloaded"}`, 200, KeepPresent, true},
		"it is gone":         {`[]`, `{"error":"Transfer not found"}`, 404, KeepGone, true},
		"a state unheard of": {`[]`, `{"status":"expired"}`, 200, KeepUnknown, true},
		"other words":        {`[]`, `{"error":"No such transfer"}`, 404, KeepUnknown, true},
		"a page":             {`[]`, `<html>not found</html>`, 404, KeepUnknown, true},
		"its login refused":  {`[]`, `{"error":"NOAUTH"}`, 401, KeepUnknown, true},
		"no list":            {`{}`, `{"error":"Transfer not found"}`, 404, KeepUnknown, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridOffcloud}, func(_ string, r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/cloud/history":
					return 200, tc.history
				case "/cloud/status", "/cloud/explore/7":
					return tc.code, tc.status
				}
				return 200, ""
			})
			o := s.ObserveKeepAccount(t.Context(), "id-"+config.DebridOffcloud, obsClock)
			ask := o.MissingLookup()
			if o.CanProveAbsence() || (ask != nil) != tc.asked {
				t.Fatalf("proves absence %t, asks %t: %v", o.CanProveAbsence(), ask != nil, o.Err)
			}
			if ask == nil {
				return
			}
			if got := ask(t.Context(), "7"); got.Answer != tc.want || got.Answer == KeepPresent && !got.Names(testHash) {
				t.Errorf("%+v", got)
			}
		})
	}
}

package match

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// With the production activation, a Keep add goes to the first account,
// in provider order, whose kind takes Keep adds here: an account of a kind
// that is off is passed over without a send, and with none the job parks
// as adds-off. A cluster sends nothing.
func TestExecuteActivatedAccounts(t *testing.T) {
	rd, ad, tb, oc := config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud
	for _, tc := range []struct {
		kinds     []string
		clustered bool
		want      string // the kind that receives the add; "" for none
	}{
		{[]string{ad, rd}, false, ad},
		{[]string{rd, ad}, false, rd},
		{[]string{tb, ad}, false, tb},
		{[]string{oc, tb, rd}, false, oc},
		{[]string{tb, oc}, false, tb},
		{[]string{ad}, false, ad},
		{[]string{ad, oc}, false, ad},
		{[]string{oc}, false, oc},
		{[]string{oc}, true, ""},
		{[]string{ad}, true, ""},
		{[]string{rd}, true, ""},
		{[]string{tb, rd}, true, ""},
	} {
		t.Run(fmt.Sprintf("%s/clustered=%t", strings.Join(tc.kinds, ","), tc.clustered), func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			s.Download = func() bool { return false }
			adds := 0
			transport := scriptedProvider(t, s, j, tc.want, "ready", &adds)
			cfg := config.Debrid{RemoveUncached: true}
			for i, kind := range tc.kinds {
				cfg.Providers = append(cfg.Providers, config.DebridProvider{ID: fmt.Sprintf("p%d", i), Kind: kind, Enabled: true, APIKey: "test-key-123"})
			}
			svc := debrid.NewService(cfg, debrid.Options{DB: store.OpenTest(t), InstallID: s.InstallID, ProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: transport}, ReadyPolls: 1, PollInterval: time.Millisecond}})
			t.Cleanup(svc.Close)
			svc.ActivateKeep(tc.clustered)
			s.Inventories, s.Add = svc.KeepInventories, svc.AcquireForKeep
			r := s.NewPass().Run(ctx, j)
			if tc.want == "" {
				if adds != 0 || r.Settle != nil || r.Verdict != runner.AddsOff {
					t.Fatalf("sent %d, %+v", adds, r)
				}
				return
			}
			got := settle(t, s, j, r)
			if adds != 1 || got.Adds != 1 || got.Status != keep.JobDone {
				t.Fatalf("sent %d: %+v %v", adds, got, r.Err)
			}
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			routes := must(s.Store.AllRoutes(ctx, b.HoldID))
			if len(routes) != 1 || cfg.Providers[slices.Index(tc.kinds, tc.want)].ID != routes[0].ProviderID {
				t.Fatalf("held on %+v, want the %s account", routes, tc.want)
			}
		})
	}
}

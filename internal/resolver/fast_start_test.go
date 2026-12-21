package resolver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// TestAutoFastStart states the request rule shared by the exits that start
// Auto from a copy already known: each row breaks one condition.
func TestAutoFastStart(t *testing.T) {
	play := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
	yes := func() bool { return true }
	rows := []struct {
		name  string
		ctx   context.Context
		req   func(*core.ResolveRequest)
		trace Trace
		saved savedChoices
		known bool // knownCopyOnly is expected to refuse; autoFastStart still admits
		want  bool
	}{
		{name: "auto play", want: true},
		{name: "not a playback search", ctx: context.Background()},
		{name: "speculative", trace: Trace{Speculative: true}},
		{name: "selector", req: func(r *core.ResolveRequest) { r.Prefer = "rel:1" }},
		{name: "preferred only", req: func(r *core.ResolveRequest) { r.PreferredOnly = true }},
		{name: "download", req: func(r *core.ResolveRequest) { r.Client.Download = true }},
		{name: "broadcast", req: func(r *core.ResolveRequest) { r.Client.BroadcastBitrateKbps = 8000 }},
		{name: "disc navigation", ctx: core.WithDiscNavigation(play)},
		{name: "channel check", ctx: context.WithValue(play, channelAvailabilityKey{}, true)},
		{name: "pin", saved: savedChoices{pin: true}},
		{name: "title choice", saved: savedChoices{title: yes}},
		{name: "show choice", saved: savedChoices{show: yes}},
		{name: "probe", ctx: core.WithPlaybackProbe(play), known: true, want: true},
		{name: "keep work", ctx: core.WithKeptBackground(play), known: true, want: true},
		{name: "codec wish", req: func(r *core.ResolveRequest) { r.PreferVideoCodec = "hevc" }, known: true, want: true},
		{name: "original download", req: func(r *core.ResolveRequest) { r.Client.OriginalDownload = true }, known: true, want: true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			ctx := row.ctx
			if ctx == nil {
				ctx = play
			}
			req := core.ResolveRequest{Title: &core.Title{Type: core.TypeMovie}}
			if row.req != nil {
				row.req(&req)
			}
			if got := autoFastStart(ctx, req, &row.trace, row.saved); got != row.want {
				t.Fatalf("autoFastStart = %t, want %t", got, row.want)
			}
			if got := knownCopyOnly(ctx, req, core.QualityProfile{}); got == row.known {
				t.Fatalf("knownCopyOnly = %t", got)
			}
		})
	}
	plugin := core.QualityProfile{PluginScores: map[string]json.RawMessage{core.RankPluginPrefix + "a/b": json.RawMessage("{}")}}
	if knownCopyOnly(play, core.ResolveRequest{}, plugin) {
		t.Fatal("plugin ranking admitted")
	}
}

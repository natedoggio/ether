package playback

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// TestHeldSource: only a payload opened from a recorded Keep item is a held
// source.
func TestHeldSource(t *testing.T) {
	hash := strings.Repeat("b", 40)
	held := debrid.Payload{Provider: "rd", Kind: "realdebrid", InfoHash: hash, Path: "a.mkv", Size: 1, Held: true}
	ordinary := held
	ordinary.Held = false
	for _, row := range []struct {
		name string
		res  *core.Resolution
		want bool
	}{
		{"held payload", &core.Resolution{NZB: held.Encode()}, true},
		{"ordinary payload", &core.Resolution{NZB: ordinary.Encode()}, false},
		{"not a debrid payload", &core.Resolution{NZB: []byte("nzb")}, false},
		{"no resolution", nil, false},
	} {
		if got := heldSource(row.res); got != row.want {
			t.Errorf("%s: heldSource=%t", row.name, got)
		}
	}

}

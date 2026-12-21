package playback

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// heldSource reports a resolution whose payload was opened from a recorded
// Keep item (debrid Payload.Held).
func heldSource(res *core.Resolution) bool {
	if res == nil || !debrid.IsPayload(res.NZB) {
		return false
	}
	p, err := debrid.DecodePayload(res.NZB)
	return err == nil && p.Held
}

package resolver

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// PinChanged hears of every title whose pin this node writes, after the
// write, and of a title before its pin is read again for another node's
// change; a full reload names every title (zero).
func TestPinChangedNamesTitles(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got []core.RatingKey
	svc := upkeepCfgService(t, false, Options{PinChanged: func(k core.RatingKey) {
		mu.Lock()
		got = append(got, k)
		mu.Unlock()
	}})
	take := func() []core.RatingKey {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}
	take() // the start-up read
	rel := torrentRel("a", upkeepA)
	for _, step := range []struct {
		name string
		do   func() error
		want []core.RatingKey
	}{
		{"strict pin", func() error { _, err := svc.Pin(ctx, core.MovieKey(1), "", rel, ""); return err }, []core.RatingKey{core.MovieKey(1)}},
		{"status note", func() error {
			svc.notePinStatus(ctx, core.MovieKey(1), rel.ID, PinUnavailable, "", "", false)
			return nil
		}, []core.RatingKey{core.MovieKey(1)}},
		{"reload of another node's change", func() error { svc.reloadPin(ctx, core.MovieKey(2)); return nil }, []core.RatingKey{core.MovieKey(2)}},
		{"full reload", func() error { svc.loadPins(ctx); return nil }, []core.RatingKey{0}},
		{"unpin", func() error { _, err := svc.Unpin(ctx, core.MovieKey(1)); return err }, []core.RatingKey{core.MovieKey(1)}},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := take(); !slices.Equal(got, step.want) {
			t.Fatalf("%s: heard %v, want %v", step.name, got, step.want)
		}
	}
}

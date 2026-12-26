package debrid

import (
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a sent add's no is about. Most of them also read as not cached, so that
// comes last.
func TestKeepNoOf(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want KeepNo
	}{
		{ErrBlocked, KeepNoBlocked}, {ErrBlockedHash, KeepNoBlocked}, {ErrBlockedFile, KeepNoBlocked}, {keepEnded(t.Context(), errKeepItemFailed), KeepNoBlocked},
		{fmt.Errorf("%w: %w", errKeepItemFailed, ErrTooLarge), KeepNoTooLarge},
		{ErrAddRefused, KeepNoDeclined}, {errKeepRDDeclined, KeepNoDeclined}, {ErrTooLarge, KeepNoTooLarge}, {ErrGone, KeepNoDeclined}, {errKeepHeld, KeepNoDeclined}, {ErrDownloadLimit, KeepNoDeclined},
		{core.ErrNotCached, KeepNoUncached}, {core.ErrPrivateUncached, KeepNoUncached},
		{errKeepDead, KeepNoUse}, {core.ErrWrongContent, KeepNoUse}, {errNoVideo, KeepNoUse}, {core.ErrReleaseRejected, KeepNoUse}, {core.ErrNoMatchingReleaseFile, KeepNoUse},
		{ErrAuth, KeepNoUse}, {ErrTransport, KeepNoUse}, {errors.New("anything"), KeepNoUse},
	} {
		if got := KeepNoOf(fmt.Errorf("one: %w", tc.err)); got != tc.want {
			t.Errorf("%v: %d, want %d", tc.err, got, tc.want)
		}
	}
}

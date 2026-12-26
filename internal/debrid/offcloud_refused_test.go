package debrid

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// What a refused add says is one of a few classes, and each leaves out something
// else: the torrent on this account, the account for now, or nothing.
func TestOffcloudRefusals(t *testing.T) {
	classes := []error{ErrTooLarge, ErrStoredLimit, ErrDownloadLimit, ErrAddRefused, ErrRateLimited, ErrBlocked, ErrAuth}
	for _, tc := range []struct {
		status int
		words  string
		want   error // nil: none of them
	}{
		{200, "File size exceeds the maximum", ErrTooLarge},
		{400, "Over the file size limit", ErrTooLarge},
		{200, "Your cloud storage is full", ErrStoredLimit},
		{403, "Storage limit reached", ErrAuth}, // the status decides
		{200, "Storage limit reached", ErrStoredLimit},
		{200, "You have reached the limit of active downloads", ErrDownloadLimit},
		{200, "Too many active downloads", ErrDownloadLimit},
		{429, "Too many transfers", ErrDownloadLimit},
		{200, "Too many requests", ErrRateLimited},
		{200, "Too many download requests", ErrRateLimited},
		{200, "Rate limit exceeded", ErrRateLimited},
		{200, "Invalid magnet link", ErrAddRefused},
		{200, "Blocked (DMCA)", ErrBlocked},
		{200, "Something went wrong", nil},
		{500, "Your cloud storage is full", nil},
		{503, "Too many active downloads", nil},
	} {
		t.Run(fmt.Sprint(tc.status, " ", tc.words), func(t *testing.T) {
			e := ocError{Error: tc.words}
			got := keepCloudRefusal(tc.status, e, ocClassify(tc.status, e))
			for _, class := range classes {
				if tc.want == nil && class == ErrRateLimited && tc.status == 503 {
					continue // as for a Play
				}
				if errors.Is(got, class) != errors.Is(tc.want, class) {
					t.Errorf("%v: is %v %t", got, class, !errors.Is(tc.want, class))
				}
			}
		})
	}
}

// An id that repeats the key is none: it would be asked for in an address.
func TestOffcloudIDIsNotTheKey(t *testing.T) {
	f := newLifecycle(t, config.DebridOffcloud, "ready")
	f.cached.Store(true)
	asked := false
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/cloud":
			fmt.Fprintf(w, `{"requestId":%q,"originalLink":"magnet:?xt=urn:btih:%s"}`, testKey, testHash)
			return true
		case "/cloud/status", "/cloud/explore/" + testKey:
			asked = true
		}
		return false
	})
	s := keepAll(f.service(store.OpenTest(t), nil))
	r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
	if r.Outcome != KeepUncertain || r.ItemID != "" || err == nil || asked {
		t.Errorf("asked for it %t, %+v: %v", asked, r, err)
	}
}

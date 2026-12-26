package debrid

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// keepPreSendSentinels is every sentinel error of this package and every
// core error it uses, with the class a Keep add that returned it before
// sending gets. A new sentinel must be added here, and a row added to
// keepPreSend when it must not abort.
var keepPreSendSentinels = []struct {
	name  string
	err   error
	class KeepPreSend
}{
	// KeepPreSendRefused
	{"ErrAddRefused", ErrAddRefused, KeepPreSendRefused},
	{"ErrBlocked", ErrBlocked, KeepPreSendRefused},
	{"ErrBlockedFile", ErrBlockedFile, KeepPreSendRefused},
	{"ErrBlockedHash", ErrBlockedHash, KeepPreSendRefused},
	{"ErrTooLarge", ErrTooLarge, KeepPreSendRefused},
	{"errAddNameSkipped", errAddNameSkipped, KeepPreSendRefused},
	{"errKeepMarked", errKeepMarked, KeepPreSendRefused},
	{"errItemEnded", errItemEnded, KeepPreSendRefused},
	{"errKeepNoSelection", errKeepNoSelection, KeepPreSendRefused},
	{"errKeepNotChosen", errKeepNotChosen, KeepPreSendRefused},
	{"errKeepOtherShow", errKeepOtherShow, KeepPreSendRefused},
	{"errKeepDead", errKeepDead, KeepPreSendRefused},
	{"errKeepPrivateSelect", errKeepPrivateSelect, KeepPreSendRefused},
	{"errKeepPrivate", errKeepPrivate, KeepPreSendAbort}, // the next pass builds the add as private
	{"errKeepRDDeclined", errKeepRDDeclined, KeepPreSendRefused},
	{"errNoUsableNonVideo", errNoUsableNonVideo, KeepPreSendRefused},
	{"errNoVideo", errNoVideo, KeepPreSendRefused},
	{"errNotCachedElsewhere", errNotCachedElsewhere, KeepPreSendRefused},
	{"errProviderZipped", errProviderZipped, KeepPreSendRefused},
	{"errRDAddBlockedRecorded", errRDAddBlockedRecorded, KeepPreSendRefused},
	{"errSelectionMismatch", errSelectionMismatch, KeepPreSendRefused},
	{"core.ErrDownloadRefused", core.ErrDownloadRefused, KeepPreSendRefused},
	{"core.ErrNoMatchingReleaseFile", core.ErrNoMatchingReleaseFile, KeepPreSendRefused},
	{"core.ErrNoUsableFile", core.ErrNoUsableFile, KeepPreSendRefused},
	{"core.ErrNotCached", core.ErrNotCached, KeepPreSendRefused},
	{"core.ErrNotMediaFile", core.ErrNotMediaFile, KeepPreSendRefused},
	{"core.ErrPrivateUncached", core.ErrPrivateUncached, KeepPreSendRefused},
	{"core.ErrReleaseRejected", core.ErrReleaseRejected, KeepPreSendRefused},
	{"core.ErrWrongContent", core.ErrWrongContent, KeepPreSendRefused},
	// KeepPreSendOff
	{"ErrKeepAddsOff", ErrKeepAddsOff, KeepPreSendOff},
	{"ErrKeepBackupRefused", ErrKeepBackupRefused, KeepPreSendOff},
	{"ErrKeepUnmeasured", ErrKeepUnmeasured, KeepPreSendOff},
	{"errKeepTrialStays", errKeepTrialStays, KeepPreSendOff},
	{"ErrNoProvider", ErrNoProvider, KeepPreSendOff},
	{"errDebridgeNoUpstream", errDebridgeNoUpstream, KeepPreSendOff},
	{"errDebridgeQuota", errDebridgeQuota, KeepPreSendOff},
	// KeepPreSendUnread
	{"ErrAuth", ErrAuth, KeepPreSendUnread},
	{"errKeepLogin", errKeepLogin, KeepPreSendUnread},
	{"core.ErrDebridAuth", core.ErrDebridAuth, KeepPreSendUnread},
	// KeepPreSendHeld
	{"errKeepHeld", errKeepHeld, KeepPreSendHeld},
	// KeepPreSendWait
	{"ErrDownloadLimit", ErrDownloadLimit, KeepPreSendWait},
	{"ErrStoredLimit", ErrStoredLimit, KeepPreSendWait},
	{"errAddsPaused", errAddsPaused, KeepPreSendWait},
	{"errKeepRefusalWait", errKeepRefusalWait, KeepPreSendWait},
	{"errRDAddPaused", errRDAddPaused, KeepPreSendWait},
	{"ErrKeepNoPlace", ErrKeepNoPlace, KeepPreSendWait},
	{"core.ErrDownloadLimit", core.ErrDownloadLimit, KeepPreSendWait},
	{"core.ErrDownloadPaused", core.ErrDownloadPaused, KeepPreSendWait},
	{"core.ErrStoredLimit", core.ErrStoredLimit, KeepPreSendWait},
	// KeepPreSendSpent
	{"ErrKeepSendCap", ErrKeepSendCap, KeepPreSendSpent},
	// KeepPreSendAbort
	{"core.ErrDownloadQueued", core.ErrDownloadQueued, KeepPreSendAbort},
	{"ErrAccountsChanged", ErrAccountsChanged, KeepPreSendAbort},
	{"ErrGone", ErrGone, KeepPreSendAbort},
	{"ErrHeldUnavailable", ErrHeldUnavailable, KeepPreSendAbort},
	{"ErrKeepDenied", ErrKeepDenied, KeepPreSendAbort},
	{"ErrKeepInvalid", ErrKeepInvalid, KeepPreSendAbort},
	{"ErrKeepVetoed", ErrKeepVetoed, KeepPreSendAbort},
	{"ErrListIncomplete", ErrListIncomplete, KeepPreSendAbort},
	{"ErrFilesIncomplete", ErrFilesIncomplete, KeepPreSendRefused},
	{"errKeepUnusable", errKeepUnusable, KeepPreSendRefused},
	{"ErrPending", ErrPending, KeepPreSendAbort},
	{"ErrPlayCacheDeferred", ErrPlayCacheDeferred, KeepPreSendAbort},
	{"ErrProviderMediaRefused", ErrProviderMediaRefused, KeepPreSendAbort},
	{"ErrRateLimited", ErrRateLimited, KeepPreSendAbort},
	{"ErrTorrentDescriptorDeferred", ErrTorrentDescriptorDeferred, KeepPreSendAbort},
	{"ErrTransient", ErrTransient, KeepPreSendAbort},
	{"ErrTransport", ErrTransport, KeepPreSendAbort},
	{"ErrUnsupported", ErrUnsupported, KeepPreSendAbort},
	{"errADList", errADList, KeepPreSendAbort},
	{"errAPIResponseTooLarge", errAPIResponseTooLarge, KeepPreSendAbort},
	{"errBackgroundUndecided", errBackgroundUndecided, KeepPreSendAbort},
	{"errBodyStalled", errBodyStalled, KeepPreSendAbort},
	{"errClaimAbandoned", errClaimAbandoned, KeepPreSendAbort},
	{"errClaimBusy", errClaimBusy, KeepPreSendAbort},
	{"errClaimDropped", errClaimDropped, KeepPreSendAbort},
	{"errDeadHostCandidate", errDeadHostCandidate, KeepPreSendAbort},
	{"errDuplicateTorrent", errDuplicateTorrent, KeepPreSendAbort},
	{"errFileMissing", errFileMissing, KeepPreSendAbort},
	{"errFirstByteStalled", errFirstByteStalled, KeepPreSendAbort},
	{"errHeldAmbiguous", errHeldAmbiguous, KeepPreSendAbort},
	{"errHeldLinkSize", errHeldLinkSize, KeepPreSendAbort},
	{"errHeldLinkStale", errHeldLinkStale, KeepPreSendAbort},
	{"errHeldNotChosen", errHeldNotChosen, KeepPreSendAbort},
	{"errHeldNotReady", errHeldNotReady, KeepPreSendAbort},
	{"errHeldNotSelected", errHeldNotSelected, KeepPreSendAbort},
	{"errHeldOtherItem", errHeldOtherItem, KeepPreSendAbort},
	{"errKeepClaimOther", errKeepClaimOther, KeepPreSendAbort},
	{"errKeepClosed", errKeepClosed, KeepPreSendAbort},
	{"errKeepItemFailed", errKeepItemFailed, KeepPreSendAbort},
	{"errKeepItemGone", errKeepItemGone, KeepPreSendAbort},
	{"errKeepLeftover", errKeepLeftover, KeepPreSendAbort},
	{"errKeepLinkRefused", errKeepLinkRefused, KeepPreSendAbort},
	{"errKeepLookupAccount", errKeepLookupAccount, KeepPreSendAbort},
	{"errKeepLookupAnswer", errKeepLookupAnswer, KeepPreSendAbort},
	{"errKeepLookupID", errKeepLookupID, KeepPreSendAbort},
	{"errKeepNoClaim", errKeepNoClaim, KeepPreSendAbort},
	{"errKeepNotQueued", errKeepNotQueued, KeepPreSendAbort},
	{"errKeepOtherOp", errKeepOtherOp, KeepPreSendAbort},
	{"errKeepPaced", errKeepPaced, KeepPreSendAbort},
	{"errKeepPlayWaiting", errKeepPlayWaiting, KeepPreSendAbort},
	{"errKeepReadSlow", errKeepReadSlow, KeepPreSendAbort},
	{"errKeepSecondAdd", errKeepSecondAdd, KeepPreSendAbort},
	{"errKeepSelectCap", errKeepSelectCap, KeepPreSendAbort},
	{"errKeepSelectOwner", errKeepSelectOwner, KeepPreSendAbort},
	{"errKeepDownloadOff", errKeepDownloadOff, KeepPreSendAbort},
	{"errKeepListChanged", errKeepListChanged, KeepPreSendAbort},
	{"errKeepRow", errKeepRow, KeepPreSendAbort},
	{"errKeepUnadmitted", errKeepUnadmitted, KeepPreSendAbort},
	{"errKeepUnbound", errKeepUnbound, KeepPreSendAbort},
	{"errKeepInHistory", errKeepInHistory, KeepPreSendAbort},
	{"ErrKeepRequestsSpent", ErrKeepRequestsSpent, KeepPreSendAbort},
	{"errKeepUnconfirmed", errKeepUnconfirmed, KeepPreSendAbort},
	{"errLinkExpired", errLinkExpired, KeepPreSendAbort},
	{"errLinkMoved", errLinkMoved, KeepPreSendAbort},
	{"errListNotCounted", errListNotCounted, KeepPreSendAbort},
	{"errListOpen", errListOpen, KeepPreSendAbort},
	{"errKeepNoFile", errKeepNoFile, KeepPreSendAbort},
	{"errListUnsettled", errListUnsettled, KeepPreSendAbort},
	{"errMalformedProviderLink", errMalformedProviderLink, KeepPreSendAbort},
	{"errMissingContentRange", errMissingContentRange, KeepPreSendAbort},
	{"errOtherItem", errOtherItem, KeepPreSendAbort},
	{"errProviderCredentialEcho", errProviderCredentialEcho, KeepPreSendAbort},
	{"errRDAddUnconfirmed", errRDAddUnconfirmed, KeepPreSendAbort},
	{"errRDGoneListed", errRDGoneListed, KeepPreSendAbort},
	{"errRDNoLink", errRDNoLink, KeepPreSendAbort},
	{"errRDHashChanged", errRDHashChanged, KeepPreSendAbort},
	{"errRDHeadUnread", errRDHeadUnread, KeepPreSendAbort},
	{"errRDListBudget", errRDListBudget, KeepPreSendAbort},
	{"errRDListCountMissing", errRDListCountMissing, KeepPreSendAbort},
	{"errRDListUnknown", errRDListUnknown, KeepPreSendAbort},
	{"errRDRowUnread", errRDRowUnread, KeepPreSendAbort},
	{"errRemovalKept", errRemovalKept, KeepPreSendAbort},
	{"errRemovalQuery", errRemovalQuery, KeepPreSendAbort},
	{"errRunCancelled", errRunCancelled, KeepPreSendAbort},
	// The account clean-up's own: it adds nothing.
	{"ErrCleanupCluster", ErrCleanupCluster, KeepPreSendAbort},
	{"ErrCleanupImport", ErrCleanupImport, KeepPreSendAbort},
	{"ErrCleanupNoKeep", ErrCleanupNoKeep, KeepPreSendAbort},
	{"ErrCleanupNotReady", ErrCleanupNotReady, KeepPreSendAbort},
	{"ErrCleanupPins", ErrCleanupPins, KeepPreSendAbort},
	{"ErrCleanupSlow", ErrCleanupSlow, KeepPreSendAbort},
	{"ErrCleanupUnavailable", ErrCleanupUnavailable, KeepPreSendAbort},
	{"ErrCleanupUnknownPin", ErrCleanupUnknownPin, KeepPreSendAbort},
	{"errCleanupBusy", errCleanupBusy, KeepPreSendAbort},
	{"errCleanupUndecided", errCleanupUndecided, KeepPreSendAbort},
	// The account restore's own: the matcher makes none of its adds.
	{"ErrRestoreAccount", ErrRestoreAccount, KeepPreSendAbort},
	{"ErrRestoreCluster", ErrRestoreCluster, KeepPreSendAbort},
	{"ErrRestoreDownloads", ErrRestoreDownloads, KeepPreSendAbort},
	{"ErrRestoreListing", ErrRestoreListing, KeepPreSendAbort},
	{"ErrRestorePartial", ErrRestorePartial, KeepPreSendAbort},
	{"ErrRestorePrivate", ErrRestorePrivate, KeepPreSendAbort},
	{"ErrRestoreUnavailable", ErrRestoreUnavailable, KeepPreSendAbort},
	{"errRestoreChoice", errRestoreChoice, KeepPreSendAbort},
	{"errRestoreConverting", errRestoreConverting, KeepPreSendAbort},
	{"errRestoreFailed", errRestoreFailed, KeepPreSendAbort},
	{"errRestoreNotOurs", errRestoreNotOurs, KeepPreSendAbort},
	{"errRestoreRecord", errRestoreRecord, KeepPreSendAbort},
	{"errRestoreSentLately", errRestoreSentLately, KeepPreSendAbort},
	{"errRestoreTaken", errRestoreTaken, KeepPreSendAbort},
	{"errRestoreUnfinished", errRestoreUnfinished, KeepPreSendAbort},
	{"errStoredRows", errStoredRows, KeepPreSendAbort},
	{"errServerAsked", errServerAsked, KeepPreSendAbort},
	{"errServerStillFails", errServerStillFails, KeepPreSendAbort},
	{"errSpeedDialBusy", errSpeedDialBusy, KeepPreSendAbort},
	{"core.ErrArticleCorrupt", core.ErrArticleCorrupt, KeepPreSendAbort},
	{"core.ErrArticleMissing", core.ErrArticleMissing, KeepPreSendAbort},
	{"core.ErrBudgetExhausted", core.ErrBudgetExhausted, KeepPreSendAbort},
	{"core.ErrDebridAddPaced", core.ErrDebridAddPaced, KeepPreSendAbort},
	{"core.ErrDebridThrottled", core.ErrDebridThrottled, KeepPreSendAbort},
	{"core.ErrDownloadWaiting", core.ErrDownloadWaiting, KeepPreSendAbort},
	{"core.ErrForegroundOnly", core.ErrForegroundOnly, KeepPreSendAbort},
	{"core.ErrNoTorrentSources", core.ErrNoTorrentSources, KeepPreSendAbort},
	{"core.ErrNotAvailable", core.ErrNotAvailable, KeepPreSendAbort},
	{"core.ErrOriginalLost", core.ErrOriginalLost, KeepPreSendAbort},
	{"core.ErrPrepareSlow", core.ErrPrepareSlow, KeepPreSendAbort},
	{"core.ErrPreparing", core.ErrPreparing, KeepPreSendAbort},
	{"core.ErrScopedQueueBusy", core.ErrScopedQueueBusy, KeepPreSendAbort},
	{"core.ErrSourceUnavailable", core.ErrSourceUnavailable, KeepPreSendAbort},
	{"core.ErrStreamLimit", core.ErrStreamLimit, KeepPreSendAbort},
	{"core.ErrWaitingForSlot", core.ErrWaitingForSlot, KeepPreSendAbort},
}

// Every sentinel error is classified: a new one fails here until it is
// listed with its class, and the table must give that class.
func TestKeepPreSendCoversEverySentinel(t *testing.T) {
	listed := map[string]bool{}
	for _, c := range keepPreSendSentinels {
		listed[c.name] = true
		if got := KeepPreSendOf(c.err); got != c.class {
			t.Errorf("%s: class %d, listed %d", c.name, got, c.class)
		}
	}
	found := map[string]bool{}
	fs := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			f, err := parser.ParseFile(fs, name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
	}
	sentinel := func(name string) bool {
		rest, ok := strings.CutPrefix(name, "Err")
		if !ok {
			rest, ok = strings.CutPrefix(name, "err")
		}
		return ok && rest != "" && rest[0] >= 'A' && rest[0] <= 'Z'
	}
	for _, f := range files {
		for _, d := range f.Decls {
			if g, ok := d.(*ast.GenDecl); ok && g.Tok == token.VAR {
				for _, spec := range g.Specs {
					for _, n := range spec.(*ast.ValueSpec).Names {
						if sentinel(n.Name) {
							found[n.Name] = true
						}
					}
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "core" && sentinel(sel.Sel.Name) {
					found["core."+sel.Sel.Name] = true
				}
			}
			return true
		})
	}
	if len(found) < 100 {
		t.Fatalf("found only %d sentinels: the scan is broken", len(found))
	}
	for name := range found {
		if !listed[name] {
			t.Errorf("%s: a sentinel error with no class for a Keep add; list it in keepPreSendSentinels", name)
		}
	}
	for name := range listed {
		if !found[name] {
			t.Errorf("%s: listed but no longer declared or used here", name)
		}
	}
}

// No row of keepPreSend is hidden by an earlier one of another class.
func TestKeepPreSendRowsReachable(t *testing.T) {
	for _, row := range keepPreSend {
		if got := KeepPreSendOf(row.err); got != row.class {
			t.Errorf("%v: class %d, row says %d", row.err, got, row.class)
		}
	}
	// KeepAccountWait is the Wait class, nothing more.
	for _, e := range keepPreSendSentinels {
		if KeepAccountWait(e.err) != (e.class == KeepPreSendWait) {
			t.Errorf("%s: KeepAccountWait %v, class %d", e.name, KeepAccountWait(e.err), e.class)
		}
	}
}

// The errors a Keep add returns before a send, as they arrive: wrapped,
// joined, behind the boundary's refusal or a veto.
func TestKeepPreSendOf(t *testing.T) {
	invalid := fmt.Errorf("debrid: the release's torrent is not its info hash: %w", errors.Join(ErrKeepInvalid, core.ErrReleaseRejected))
	for _, c := range []struct {
		err  error
		want KeepPreSend
	}{
		{errAddNameSkipped, KeepPreSendRefused},
		{errKeepMarked, KeepPreSendRefused},
		{errKeepRDDeclined, KeepPreSendRefused},
		{invalid, KeepPreSendRefused},
		{fmt.Errorf("debrid: private torrent has no valid info hash: %w", core.ErrReleaseRejected), KeepPreSendRefused},
		{core.ErrPrivateUncached, KeepPreSendRefused},
		{wrapPrivateNotCached(true, core.ErrNotCached), KeepPreSendRefused},
		{errNotCachedElsewhere, KeepPreSendRefused},
		{fmt.Errorf("debrid: %w", ErrAuth), KeepPreSendUnread},
		{&core.SourceCooldownError{Until: time.Now(), Cause: errKeepLogin}, KeepPreSendUnread},
		{ErrKeepAddsOff, KeepPreSendOff},
		{&core.SourceCooldownError{Until: time.Now(), Cause: errKeepHeld}, KeepPreSendHeld},
		{errKeepLeftover, KeepPreSendAbort},
		{keepWaitError("realdebrid", time.Now()), KeepPreSendWait},
		{core.ErrDownloadLimit, KeepPreSendWait},
		{ErrKeepSendCap, KeepPreSendSpent},
		{nil, KeepPreSendAbort},
		{keepInvalid("no authorization"), KeepPreSendAbort},
		{fmt.Errorf("%w: %w", ErrKeepDenied, ErrBlockedHash), KeepPreSendAbort},
		{fmt.Errorf("%w: %w", ErrKeepVetoed, ErrBlockedHash), KeepPreSendAbort},
		{errors.Join(errKeepClosed, core.ErrNotCached), KeepPreSendAbort},
		{errKeepPaced, KeepPreSendAbort},
		{core.ErrWaitingForSlot, KeepPreSendAbort},
		{ErrRateLimited, KeepPreSendAbort},
		{ErrTransport, KeepPreSendAbort},
		{errors.New("unknown"), KeepPreSendAbort},
	} {
		if got := KeepPreSendOf(c.err); got != c.want {
			t.Errorf("%v: %d, want %d", c.err, got, c.want)
		}
	}
}

// The pause after a refused login comes from the answer to the add. When the
// provider took the add and refuses a later request of it, the next title still
// has its add on that account.
func TestKeepLoginPauseIsTheAdds(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud} {
		for _, refused := range []string{"add", "later"} {
			t.Run(kind+"/"+refused, func(t *testing.T) {
				f := newLifecycle(t, kind, "ready")
				sent, refuses := 0, true
				intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
					add := endpointClass(apiRequest{method: r.Method, path: r.URL.Path, query: r.URL.Query()}) == "add"
					if add {
						sent++
					}
					if !refuses || sent == 0 || add != (refused == "add") {
						return false
					}
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(map[string]string{
						config.DebridRealDebrid: `{"error":"bad_token","error_code":8}`,
						config.DebridAllDebrid:  `{"status":"error","error":{"code":"AUTH_BAD_APIKEY","message":"x"}}`,
						config.DebridTorBox:     `{"success":false,"error":"BAD_TOKEN","detail":"x","data":null}`,
						config.DebridOffcloud:   `{"error":"Unauthorized"}`,
					}[kind]))
					return true
				})
				s := keepAll(f.service(store.OpenTest(t), nil))
				add := func(rel core.Release) error {
					_, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: rel, Download: true}))
					return err
				}
				if err := add(keepFilm()); !errors.Is(err, ErrAuth) || sent != 1 {
					t.Fatalf("%d adds: %v", sent, err)
				}
				refuses = false
				f.clock.add(5 * time.Minute)
				rel := keepFilm()
				rel.InfoHash = heldHashB
				if err := add(rel); (sent == 2) != (refused == "later") {
					t.Fatalf("%d adds: %v", sent, err)
				}
			})
		}
	}
}

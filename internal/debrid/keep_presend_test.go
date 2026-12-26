package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// keepPreSendSentinels is every sentinel error of this package and every
// core error it uses, with the class a Keep add that returned it before
// sending gets. A new sentinel must be added here, with a row in keepPreSend
// if such an add can give it. One without a row is KeepPreSendUnnamed.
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
	{"errKeepUnproven", errKeepUnproven, KeepPreSendUnread},
	{"errKeepCacheUnread", errKeepCacheUnread, KeepPreSendUnread},
	{"errCloudCache", errCloudCache, KeepPreSendUnnamed},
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
	// KeepPreSendAbort, KeepPreSendLater and those that no add is known to give before its send
	{"ErrKeepRecord", ErrKeepRecord, KeepPreSendAbort},
	{"errKeepAccountPaused", errKeepAccountPaused, KeepPreSendLater},
	{"core.ErrDownloadQueued", core.ErrDownloadQueued, KeepPreSendAbort},
	{"ErrAccountsChanged", ErrAccountsChanged, KeepPreSendLater},
	{"ErrGone", ErrGone, KeepPreSendUnnamed},
	{"ErrHeldUnavailable", ErrHeldUnavailable, KeepPreSendUnnamed},
	{"ErrKeepDenied", ErrKeepDenied, KeepPreSendAbort},
	{"ErrKeepInvalid", ErrKeepInvalid, KeepPreSendAbort},
	{"ErrKeepVetoed", ErrKeepVetoed, KeepPreSendAbort},
	{"ErrListIncomplete", ErrListIncomplete, KeepPreSendLater},
	{"ErrFilesIncomplete", ErrFilesIncomplete, KeepPreSendRefused},
	{"errKeepUnusable", errKeepUnusable, KeepPreSendRefused},
	{"ErrPending", ErrPending, KeepPreSendLater},
	{"ErrPlayCacheDeferred", ErrPlayCacheDeferred, KeepPreSendUnnamed},
	{"ErrProviderMediaRefused", ErrProviderMediaRefused, KeepPreSendUnnamed},
	{"ErrRateLimited", ErrRateLimited, KeepPreSendLater},
	{"ErrTorrentDescriptorDeferred", ErrTorrentDescriptorDeferred, KeepPreSendUnnamed},
	{"ErrTransient", ErrTransient, KeepPreSendLater},
	{"ErrTransport", ErrTransport, KeepPreSendLater},
	{"ErrUnsupported", ErrUnsupported, KeepPreSendUnnamed},
	{"errADList", errADList, KeepPreSendUnnamed},
	{"errAPIResponseTooLarge", errAPIResponseTooLarge, KeepPreSendUnnamed},
	{"errBackgroundUndecided", errBackgroundUndecided, KeepPreSendLater},
	{"errBodyStalled", errBodyStalled, KeepPreSendUnnamed},
	{"errClaimAbandoned", errClaimAbandoned, KeepPreSendUnnamed},
	{"errClaimBusy", errClaimBusy, KeepPreSendLater},
	{"errClaimDropped", errClaimDropped, KeepPreSendUnnamed},
	{"errDeadHostCandidate", errDeadHostCandidate, KeepPreSendUnnamed},
	{"errDuplicateTorrent", errDuplicateTorrent, KeepPreSendUnnamed},
	{"errFileMissing", errFileMissing, KeepPreSendUnnamed},
	{"errFirstByteStalled", errFirstByteStalled, KeepPreSendUnnamed},
	{"errHeldAmbiguous", errHeldAmbiguous, KeepPreSendUnnamed},
	{"errHeldLinkSize", errHeldLinkSize, KeepPreSendUnnamed},
	{"errHeldLinkStale", errHeldLinkStale, KeepPreSendUnnamed},
	{"errHeldNotChosen", errHeldNotChosen, KeepPreSendUnnamed},
	{"errHeldNotReady", errHeldNotReady, KeepPreSendUnnamed},
	{"errHeldNotSelected", errHeldNotSelected, KeepPreSendUnnamed},
	{"errHeldOtherItem", errHeldOtherItem, KeepPreSendUnnamed},
	{"errKeepClaimOther", errKeepClaimOther, KeepPreSendUnnamed},
	{"errKeepClosed", errKeepClosed, KeepPreSendAbort},
	{"errKeepItemFailed", errKeepItemFailed, KeepPreSendUnnamed},
	{"errKeepItemGone", errKeepItemGone, KeepPreSendUnnamed},
	{"errKeepLeftover", errKeepLeftover, KeepPreSendLater},
	{"errKeepLinkRefused", errKeepLinkRefused, KeepPreSendUnnamed},
	{"errKeepLookupAccount", errKeepLookupAccount, KeepPreSendUnnamed},
	{"errKeepLookupAnswer", errKeepLookupAnswer, KeepPreSendUnnamed},
	{"errKeepLookupID", errKeepLookupID, KeepPreSendUnnamed},
	{"errKeepNoClaim", errKeepNoClaim, KeepPreSendUnnamed},
	{"errKeepNotQueued", errKeepNotQueued, KeepPreSendUnnamed},
	{"errKeepOtherOp", errKeepOtherOp, KeepPreSendUnnamed},
	{"errKeepPaced", errKeepPaced, KeepPreSendLater},
	{"errKeepDownload", errKeepDownload, KeepPreSendLater},
	{"errKeepPlayWaiting", errKeepPlayWaiting, KeepPreSendLater},
	{"errKeepReadSlow", errKeepReadSlow, KeepPreSendUnnamed},
	{"errKeepSecondAdd", errKeepSecondAdd, KeepPreSendUnnamed},
	{"errKeepSelectCap", errKeepSelectCap, KeepPreSendUnnamed},
	{"errKeepSelectOwner", errKeepSelectOwner, KeepPreSendUnnamed},
	{"errKeepDownloadOff", errKeepDownloadOff, KeepPreSendAbort},
	{"errKeepListChanged", errKeepListChanged, KeepPreSendLater},
	{"errKeepRow", errKeepRow, KeepPreSendLater},
	{"errKeepUnadmitted", errKeepUnadmitted, KeepPreSendAbort},
	{"errKeepUnbound", errKeepUnbound, KeepPreSendUnnamed},
	{"ErrKeepRequestsSpent", ErrKeepRequestsSpent, KeepPreSendLater},
	{"errKeepUnconfirmed", errKeepUnconfirmed, KeepPreSendLater},
	{"errLinkExpired", errLinkExpired, KeepPreSendLater},
	{"errLinkMoved", errLinkMoved, KeepPreSendLater},
	{"errListNotCounted", errListNotCounted, KeepPreSendUnnamed},
	{"errListOpen", errListOpen, KeepPreSendLater},
	{"errListUnsettled", errListUnsettled, KeepPreSendUnnamed},
	{"errMalformedProviderLink", errMalformedProviderLink, KeepPreSendLater},
	{"errMissingContentRange", errMissingContentRange, KeepPreSendLater},
	{"errOtherItem", errOtherItem, KeepPreSendUnnamed},
	{"errProviderCredentialEcho", errProviderCredentialEcho, KeepPreSendLater},
	{"errRDAddUnconfirmed", errRDAddUnconfirmed, KeepPreSendLater},
	{"errRDGoneListed", errRDGoneListed, KeepPreSendUnnamed},
	{"errRDNoLink", errRDNoLink, KeepPreSendUnnamed},
	{"errRDHashChanged", errRDHashChanged, KeepPreSendUnnamed},
	{"errRDHeadUnread", errRDHeadUnread, KeepPreSendUnnamed},
	{"errRDListBudget", errRDListBudget, KeepPreSendUnnamed},
	{"errRDListCountMissing", errRDListCountMissing, KeepPreSendUnnamed},
	{"errRDListUnknown", errRDListUnknown, KeepPreSendLater},
	{"errRDRowUnread", errRDRowUnread, KeepPreSendLater},
	{"errRemovalKept", errRemovalKept, KeepPreSendUnnamed},
	{"errRemovalTouched", errRemovalTouched, KeepPreSendUnnamed},
	{"errTrialUnread", errTrialUnread, KeepPreSendUnnamed},
	{"errRemovalQuery", errRemovalQuery, KeepPreSendUnnamed},
	{"errRunCancelled", errRunCancelled, KeepPreSendUnnamed},
	{"errSpeedDialBusy", errSpeedDialBusy, KeepPreSendUnnamed},
	{"core.ErrArticleCorrupt", core.ErrArticleCorrupt, KeepPreSendUnnamed},
	{"core.ErrArticleMissing", core.ErrArticleMissing, KeepPreSendUnnamed},
	{"core.ErrBudgetExhausted", core.ErrBudgetExhausted, KeepPreSendLater},
	{"core.ErrDebridAddPaced", core.ErrDebridAddPaced, KeepPreSendLater},
	{"core.ErrDebridThrottled", core.ErrDebridThrottled, KeepPreSendLater},
	{"core.ErrDownloadWaiting", core.ErrDownloadWaiting, KeepPreSendUnnamed},
	{"core.ErrForegroundOnly", core.ErrForegroundOnly, KeepPreSendLater},
	{"core.ErrNoTorrentSources", core.ErrNoTorrentSources, KeepPreSendUnnamed},
	{"core.ErrNotAvailable", core.ErrNotAvailable, KeepPreSendUnnamed},
	{"core.ErrOriginalLost", core.ErrOriginalLost, KeepPreSendLater},
	{"core.ErrPrepareSlow", core.ErrPrepareSlow, KeepPreSendUnnamed},
	{"core.ErrPreparing", core.ErrPreparing, KeepPreSendUnnamed},
	{"core.ErrScopedQueueBusy", core.ErrScopedQueueBusy, KeepPreSendUnnamed},
	{"core.ErrSourceUnavailable", core.ErrSourceUnavailable, KeepPreSendLater},
	{"core.ErrStreamLimit", core.ErrStreamLimit, KeepPreSendUnnamed},
	{"core.ErrWaitingForSlot", core.ErrWaitingForSlot, KeepPreSendLater},
	{"errServerAsked", errServerAsked, KeepPreSendUnnamed},
	{"errServerStillFails", errServerStillFails, KeepPreSendLater},
	{"errKeepNoFile", errKeepNoFile, KeepPreSendLater},
	// The account clean-up's own: it adds nothing.
	{"ErrCleanupBackup", ErrCleanupBackup, KeepPreSendUnnamed},
	{"ErrCleanupChoice", ErrCleanupChoice, KeepPreSendUnnamed},
	{"ErrCleanupCluster", ErrCleanupCluster, KeepPreSendUnnamed},
	{"ErrCleanupImport", ErrCleanupImport, KeepPreSendUnnamed},
	{"ErrCleanupNoKeep", ErrCleanupNoKeep, KeepPreSendUnnamed},
	{"ErrCleanupNotReady", ErrCleanupNotReady, KeepPreSendUnnamed},
	{"ErrCleanupOff", ErrCleanupOff, KeepPreSendUnnamed},
	{"ErrCleanupPins", ErrCleanupPins, KeepPreSendUnnamed},
	{"ErrCleanupPreview", ErrCleanupPreview, KeepPreSendUnnamed},
	{"ErrCleanupSlow", ErrCleanupSlow, KeepPreSendUnnamed},
	{"ErrCleanupUnavailable", ErrCleanupUnavailable, KeepPreSendUnnamed},
	{"ErrCleanupUnconfirmed", ErrCleanupUnconfirmed, KeepPreSendUnnamed},
	{"ErrCleanupUnknownPin", ErrCleanupUnknownPin, KeepPreSendUnnamed},
	{"ErrCleanupUnsupported", ErrCleanupUnsupported, KeepPreSendUnnamed},
	{"errBeingRemoved", errBeingRemoved, KeepPreSendLater},
	{"errCleanupBusy", errCleanupBusy, KeepPreSendLater},
	{"errCleanupInUse", errCleanupInUse, KeepPreSendLater},
	{"errCleanupUndecided", errCleanupUndecided, KeepPreSendLater},
	{"errStillStays", errStillStays, KeepPreSendUnnamed},
	// The account restore's own: the matcher makes none of its adds.
	{"ErrAccountAmbiguous", ErrAccountAmbiguous, KeepPreSendUnnamed},
	{"ErrRestoreAccount", ErrRestoreAccount, KeepPreSendUnnamed},
	{"ErrRestoreCluster", ErrRestoreCluster, KeepPreSendUnnamed},
	{"ErrRestoreDownloads", ErrRestoreDownloads, KeepPreSendUnnamed},
	{"ErrRestoreListing", ErrRestoreListing, KeepPreSendUnnamed},
	{"ErrRestorePartial", ErrRestorePartial, KeepPreSendUnnamed},
	{"ErrRestorePrivate", ErrRestorePrivate, KeepPreSendUnnamed},
	{"ErrRestoreUnavailable", ErrRestoreUnavailable, KeepPreSendUnnamed},
	{"errRestoreChoice", errRestoreChoice, KeepPreSendUnnamed},
	{"errRestoreConverting", errRestoreConverting, KeepPreSendUnnamed},
	{"errRestoreFailed", errRestoreFailed, KeepPreSendUnnamed},
	{"errRestoreNotOurs", errRestoreNotOurs, KeepPreSendUnnamed},
	{"errRestoreRecord", errRestoreRecord, KeepPreSendUnnamed},
	{"errRestoreSentLately", errRestoreSentLately, KeepPreSendUnnamed},
	{"errRestoreTaken", errRestoreTaken, KeepPreSendLater},
	{"errRestoreUnfinished", errRestoreUnfinished, KeepPreSendUnnamed},
	{"errStoredRows", errStoredRows, KeepPreSendUnnamed},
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

// What ends a job's step is this server's own, and this list has all of it. Anything
// else that an add gives before its send is about its account, and the others have
// their turn: another error may come in here only if it is none of an account's.
func TestKeepPreSendEndsAStep(t *testing.T) {
	ends := []string{"ErrKeepDenied", "ErrKeepInvalid", "ErrKeepRecord", "ErrKeepSendCap", "ErrKeepVetoed", "core.ErrDownloadQueued", "errKeepClosed", "errKeepDownloadOff", "errKeepPrivate", "errKeepUnadmitted"}
	var got []string
	for _, e := range keepPreSendSentinels {
		if e.class == KeepPreSendAbort || e.class == KeepPreSendSpent {
			got = append(got, e.name)
		}
	}
	if slices.Sort(got); !slices.Equal(got, ends) {
		t.Errorf("these end a step:\n %v, want\n %v", got, ends)
	}
	rows := 0
	for _, row := range keepPreSend {
		if row.class == KeepPreSendAbort || row.class == KeepPreSendSpent {
			rows++
		}
	}
	if rows != len(ends) {
		t.Errorf("%d rows end a step, %d are listed", rows, len(ends))
	}
	// Beside those the database, by its own word. A timeout alone is the account's.
	for err, want := range map[error]KeepPreSend{
		fmt.Errorf("claim: %w", &pgconn.PgError{Code: "57P01"}): KeepPreSendAbort,
		fmt.Errorf("claim: %w", sql.ErrConnDone):                KeepPreSendAbort,
		context.DeadlineExceeded:                                KeepPreSendLater,
		errors.New("something new"):                             KeepPreSendUnnamed,
	} {
		if got := KeepPreSendOf(err); got != want {
			t.Errorf("%v: class %d, want %d", err, got, want)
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
		{errKeepLeftover, KeepPreSendLater},
		{keepWaitError("realdebrid", time.Now()), KeepPreSendWait},
		{core.ErrDownloadLimit, KeepPreSendWait},
		{ErrKeepSendCap, KeepPreSendSpent},
		{nil, KeepPreSendUnnamed},
		{keepInvalid("no authorization"), KeepPreSendAbort},
		{fmt.Errorf("%w: %w", ErrKeepDenied, ErrBlockedHash), KeepPreSendAbort},
		{fmt.Errorf("%w: %w", ErrKeepVetoed, ErrBlockedHash), KeepPreSendAbort},
		{errors.Join(errKeepClosed, core.ErrNotCached), KeepPreSendAbort},
		{errKeepPaced, KeepPreSendLater},
		{core.ErrWaitingForSlot, KeepPreSendLater},
		{ErrRateLimited, KeepPreSendLater},
		{ErrTransport, KeepPreSendLater},
		{errors.New("unknown"), KeepPreSendUnnamed},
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

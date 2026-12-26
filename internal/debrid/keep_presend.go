package debrid

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// KeepPreSend is what an error from a Keep add that sent nothing and
// opened no dispatch says about the walk over the accounts.
type KeepPreSend int

const (
	// KeepPreSendUnnamed: an error that no row names. It is the account's all
	// the same, as KeepPreSendLater.
	KeepPreSendUnnamed KeepPreSend = iota
	// KeepPreSendAbort: this server's own, and no answer of the account: its
	// database, its end, a refusal of the caller's or a request built wrongly,
	// and a download that is made already. The walk stops and the job tries
	// again later. These rows are the whole list.
	KeepPreSendAbort
	// KeepPreSendLater: the account cannot be asked now, for a reason that
	// passes (paced, busy, not reached). Another may take the release.
	KeepPreSendLater
	// KeepPreSendWait: the account is full or paused; the job waits on it.
	KeepPreSendWait
	// KeepPreSendOff: this account takes no Keep adds now; the next
	// account tries.
	KeepPreSendOff
	// KeepPreSendRefused: this account will not take this release; the
	// next account tries, and a release every account refused or had off
	// is excluded for the job.
	KeepPreSendRefused
	// KeepPreSendSpent: the job has sent all the adds it may.
	KeepPreSendSpent
	// KeepPreSendHeld: the account has the release's torrent under an item
	// Keep may not use; the release is passed over there until the time the
	// error names, and the next one is tried.
	KeepPreSendHeld
	// KeepPreSendUnread: the account refuses the login, or its list is no
	// proof for a trial (errKeepUnproven), or its cache check says nothing, so it is one that cannot be read. Another may take the release; else the title waits.
	KeepPreSendUnread
)

// ErrKeepRecord is this server's own record of an add, or of what is known of
// its release, that cannot be read or written: no answer of the account.
var ErrKeepRecord = errors.New("debrid: Keep's own record cannot be read or written")

// errKeepAccountPaused is an account that Ether leaves alone for a while after
// failures in a row.
var errKeepAccountPaused = errors.New("debrid: the account is left alone for now after failures")

// keepPreSend is the one table of errors a Keep add can return before
// anything is sent, first match wins. Every sentinel error of this package and
// every core error it uses has a row here or is listed in
// TestKeepPreSendCoversEverySentinel as one that has none.
var keepPreSend = []struct {
	err   error
	class KeepPreSend
}{
	// The boundary's refusal and a veto may carry any cause; neither is
	// about the release or the account.
	{ErrKeepDenied, KeepPreSendAbort},
	{ErrKeepVetoed, KeepPreSendAbort},
	{errKeepClosed, KeepPreSendAbort},
	{errKeepUnadmitted, KeepPreSendAbort},
	{ErrKeepRecord, KeepPreSendAbort},
	{errKeepPrivate, KeepPreSendAbort},     // the next pass builds the add as private
	{errKeepDownloadOff, KeepPreSendAbort}, // meanwhile; the next pass builds it so
	{ErrKeepSendCap, KeepPreSendSpent},
	{errKeepHeld, KeepPreSendHeld},
	// Waits (KeepAccountWait).
	{core.ErrDownloadLimit, KeepPreSendWait}, // ErrDownloadLimit, ErrStoredLimit
	{core.ErrDownloadPaused, KeepPreSendWait},
	{errKeepRefusalWait, KeepPreSendWait},
	{errRDAddPaused, KeepPreSendWait},
	{ErrKeepNoPlace, KeepPreSendWait},
	// The account takes no Keep adds: switched off, none configured, no
	// backups here, nothing behind it.
	{ErrKeepAddsOff, KeepPreSendOff},
	{ErrNoProvider, KeepPreSendOff},
	{ErrKeepBackupRefused, KeepPreSendOff},
	{ErrKeepUnmeasured, KeepPreSendOff},
	{errKeepTrialStays, KeepPreSendOff},
	{core.ErrDebridAuth, KeepPreSendUnread}, // ErrAuth
	{errKeepUnproven, KeepPreSendUnread},
	{errKeepCacheUnread, KeepPreSendUnread},
	{errDebridgeNoUpstream, KeepPreSendOff},
	{errDebridgeQuota, KeepPreSendOff},
	// This release on this account: a private release it cannot add
	// unattended, not cached where only the cache may be used, blocked,
	// refused (told, remembered, Keep's mark, the name list), too large,
	// zipped, held by the account as an item without a usable file list, or
	// no release Keep may send or use.
	// A download handed to the provider's queue is something made, never a
	// refusal.
	{core.ErrDownloadQueued, KeepPreSendAbort},
	{core.ErrPrivateUncached, KeepPreSendRefused},
	{core.ErrNotCached, KeepPreSendRefused},
	{core.ErrReleaseRejected, KeepPreSendRefused},
	{core.ErrNoUsableFile, KeepPreSendRefused},
	{core.ErrNoMatchingReleaseFile, KeepPreSendRefused},
	{core.ErrNotMediaFile, KeepPreSendRefused},
	{core.ErrWrongContent, KeepPreSendRefused},
	{errKeepNoSelection, KeepPreSendRefused},
	{errKeepNotChosen, KeepPreSendRefused},
	{errKeepDead, KeepPreSendRefused},
	{errKeepPrivateSelect, KeepPreSendRefused},
	{ErrFilesIncomplete, KeepPreSendRefused},
	// A Keep add the caller built wrongly is not about the release.
	{ErrKeepInvalid, KeepPreSendAbort},
	// The account cannot be asked now. Last, for others wrap these.
	{errKeepPaced, KeepPreSendLater},
	{errKeepDownload, KeepPreSendLater},
	{errKeepAccountPaused, KeepPreSendLater},
	{errKeepPlayWaiting, KeepPreSendLater},
	{errKeepLeftover, KeepPreSendLater},
	{core.ErrWaitingForSlot, KeepPreSendLater},
	{core.ErrForegroundOnly, KeepPreSendLater}, // errBackgroundUndecided
	{core.ErrBudgetExhausted, KeepPreSendLater},
	{core.ErrDebridAddPaced, KeepPreSendLater},
	{core.ErrDebridThrottled, KeepPreSendLater},
	{ErrRateLimited, KeepPreSendLater},
	{ErrKeepRequestsSpent, KeepPreSendLater},
	{errRDAddUnconfirmed, KeepPreSendLater},
	{errClaimBusy, KeepPreSendLater},
	{ErrAccountsChanged, KeepPreSendLater},
	{ErrListIncomplete, KeepPreSendLater},
	{ErrTransient, KeepPreSendLater},
	{ErrTransport, KeepPreSendLater},
	{core.ErrSourceUnavailable, KeepPreSendLater},
	{context.DeadlineExceeded, KeepPreSendLater}, // the add's own; the caller's ends its step
	{context.Canceled, KeepPreSendLater},
}

// KeepPreSendErrors are the errors of the table, for a test of what a caller makes of
// every one of them.
func KeepPreSendErrors() (out []error) {
	for _, row := range keepPreSend {
		out = append(out, row.err)
	}
	return out
}

// KeepPreSendOf classifies err from a Keep add that sent nothing and
// opened no dispatch.
func KeepPreSendOf(err error) KeepPreSend {
	if store.IsDatabaseError(err) {
		return KeepPreSendAbort
	}
	for _, row := range keepPreSend {
		if errors.Is(err, row.err) {
			return row.class
		}
	}
	return KeepPreSendUnnamed
}

// KeepAccountWait reports a Keep add refused because the account is full
// or paused for now: the job waits on that account. Any wait row of
// keepPreSend, wherever it sits in err.
func KeepAccountWait(err error) bool {
	for _, row := range keepPreSend {
		if row.class == KeepPreSendWait && errors.Is(err, row.err) {
			return true
		}
	}
	return false
}

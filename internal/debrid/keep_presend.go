package debrid

import (
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// KeepPreSend is what an error from a Keep add that sent nothing and
// opened no dispatch says about the walk over the accounts.
type KeepPreSend int

const (
	// KeepPreSendAbort: nothing about this release or this account's
	// ability to take it; the walk stops and the job tries again later
	// (transient, paced, closing, the caller's own refusal, unknown).
	KeepPreSendAbort KeepPreSend = iota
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
	// KeepPreSendUnread: the account refuses the login, so it is one that
	// cannot be read. Another may take the release; else the title waits.
	KeepPreSendUnread
)

// keepPreSend is the one table of errors a Keep add can return before
// anything is sent, first match wins. An error matching no row aborts.
// Every sentinel error of this package and every core error it uses has
// a row here or is listed in TestKeepPreSendCoversEverySentinel as one
// that aborts.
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
}

// KeepPreSendOf classifies err from a Keep add that sent nothing and
// opened no dispatch.
func KeepPreSendOf(err error) KeepPreSend {
	for _, row := range keepPreSend {
		if errors.Is(err, row.err) {
			return row.class
		}
	}
	return KeepPreSendAbort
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

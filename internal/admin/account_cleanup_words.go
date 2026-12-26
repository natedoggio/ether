package admin

import (
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/debrid"
)

// cleanupWords says of each reason what holds the item.
var cleanupWords = map[debrid.CleanupReason]string{
	debrid.CleanupPlaying:     "a file of it is open, or was a moment ago",
	debrid.CleanupLeased:      "it is held for a play that is about to start or has just ended",
	debrid.CleanupAcquiring:   "it is being added",
	debrid.CleanupPending:     "a download of it is under way",
	debrid.CleanupOpenClaim:   "Ether added it and has not finished with it",
	debrid.CleanupUnclearSend: "Ether may have asked for it, and the service's answer never came",
	debrid.CleanupRemoving:    "a removal of it is under way",
	debrid.CleanupKept:        "a kept title has it",
	debrid.CleanupKeptCopy:    "a kept title has another copy of it",
	debrid.CleanupKeptUnread:  "a kept title has another copy of it, which may lack some of these files",
	debrid.CleanupWanted:      "a kept title is about to get it",
	debrid.CleanupSeen:        "a search for a kept title that is not over yet looked at it",
	debrid.CleanupLooking:     "by its name it may be of a title that Keep still looks for",
	debrid.CleanupUnread:      "Keep looks for an anime whose other names are still being loaded, and it may be of that",
	debrid.CleanupPinned:      "a pin names it",
	debrid.CleanupChosen:      "it was chosen for a title, or a viewer's remembered version names it",
	debrid.CleanupImport:      "an import has not finished with it",
	debrid.CleanupPrivate:     "it is private, or Ether cannot tell, so its hash alone may not bring it back",
	debrid.CleanupRecent:      "it was added in the last hours",
	debrid.CleanupUndated:     "nobody can say when it was added",
	debrid.CleanupState:       "it is neither finished nor failed, or this service removes only finished ones",
	debrid.CleanupFiles:       "its files cannot all be read",
	debrid.CleanupStays:       "it is the copy that stays, since no other one makes up for it",
	debrid.CleanupUsedBefore:  "Ether added or played it before",
	debrid.CleanupKeptBefore:  "a kept title had it before",
}

// namelessNote says of how many titles only a hash can tell what belongs to them, "" of none.
func namelessNote(titles int) string {
	switch titles {
	case 0:
		return ""
	case 1:
		return "1 title has no name yet; what belongs to it can only be told by its hash"
	}
	return fmt.Sprintf("%d titles have no name yet; what belongs to them can only be told by its hash", titles)
}

// partlyNamedNote is namelessNote for titles that may have more names than are known.
func partlyNamedNote(titles int) string {
	switch titles {
	case 0:
		return ""
	case 1:
		return "1 title may have more names than are known yet; what belongs to it under another one can only be told by its hash"
	}
	return fmt.Sprintf("%d titles may have more names than are known yet; what belongs to them under another one can only be told by its hash", titles)
}

// cleanupWhy is what holds an item, in one text.
func cleanupWhy(reasons []debrid.CleanupReason, more ...string) string {
	var each []string
	for _, r := range reasons {
		words := cleanupWords[r]
		if words == "" {
			words = string(r)
		}
		each = append(each, words)
	}
	return strings.Join(append(each, more...), "; ")
}

// refusedWhy is cleanupWhy of a chosen item that cannot go as asked.
func refusedWhy(no debrid.CleanupRefused) string {
	var more []string
	if no.LastCopy {
		more = append(more, "no copy of it would be left")
	}
	if no.NotLast {
		more = append(more, "another copy stays, so it is not the last one")
	}
	if no.NotUsed {
		more = append(more, "the preview does not show it as only used before")
	}
	return cleanupWhy(no.Reasons, more...)
}

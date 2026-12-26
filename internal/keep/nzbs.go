package keep

import (
	"slices"
	"time"
)

// What became of an NZB, in a job's attempts and in the title's history. Each
// one spends the release for this title, and for no other: another episode may
// find its file in the same NZB. One that was downloaded takes a try of its job (Job.countsNZB).
const (
	NZBRefused    = "no-nzb"           // the indexer would not hand it over, or has not after some rounds
	NZBIncomplete = "articles-missing" // articles of the title's file are gone
	NZBWrongFile  = WrongFile          // it does not have the title's file
	NZBNotMedia   = "not-media"        // encrypted, a disc, or no video at all
	NZBUnclear    = "unclear"          // the download was cut short; it is not made twice
)

// NZBUnproven notes, in a job's attempts only, an NZB that is put behind all
// others, also those of a lesser quality: its provider denies articles it
// serves, so no check can prove it, or it was handed over and several rounds said
// nothing of it.
// Nothing waits for it.
const NZBUnproven = "unproven"

// NZBAgain is how long an NZB waits after a round that said nothing of it, the first time.
// Each next wait is twice as long, up to a day.
const NZBAgain = 30 * time.Minute

var nzbResults = []string{NZBRefused, NZBIncomplete, NZBWrongFile, NZBNotMedia, NZBUnclear}

// nzb reports an attempt that says what became of an NZB. A search says
// WrongFile of a torrent too, whose attempt has its content; that of an NZB
// has none.
func (a Attempt) nzb() bool {
	return slices.Contains(nzbResults, a.Outcome) && (a.Outcome != WrongFile || a.Content == "")
}

// NZBsTried counts the NZBs a job has tried in vain.
func NZBsTried(attempts []Attempt) (n int) {
	for _, a := range attempts {
		if a.nzb() {
			n++
		}
	}
	return n
}

// Unproven reports whether the release id was put behind the others.
func Unproven(attempts []Attempt, id string) bool {
	return slices.ContainsFunc(attempts, func(a Attempt) bool { return a.ReleaseID == id && a.Outcome == NZBUnproven })
}

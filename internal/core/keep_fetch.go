package core

import "time"

// KeepIndexer is what an indexer that is there and switched on has for Keep: no NZB until
// then, zero for one now, and never by its limits.
type KeepIndexer struct {
	Until time.Time
	Never bool
}

// KeepFetchEnd is what the end of an NZB download for Keep says of the
// release.
type KeepFetchEnd int

const (
	// KeepFetchUnclear: it left, and nothing tells whether the indexer sent
	// the NZB. The zero value, so that nothing else is ever assumed.
	KeepFetchUnclear KeepFetchEnd = iota
	// KeepFetchSaved: the NZB is stored.
	KeepFetchSaved
	// KeepFetchLater: nothing was sent, or the answer only asked to wait.
	// Nothing is said of the release, and it may be asked for again.
	KeepFetchLater
	// KeepFetchOnceMore: the indexer would not hand it over now, and may
	// have counted that. It may be asked for once more.
	KeepFetchOnceMore
	// KeepFetchDay: the indexer gives Keep nothing until a known time, mostly
	// because no download is left for it today. It says nothing of the release.
	KeepFetchDay
	// KeepFetchNever: Keep may not download this release from this indexer.
	KeepFetchNever
	// KeepFetchRefused: the indexer answered, without an NZB.
	KeepFetchRefused
	// KeepFetchUnusable: the NZB has nothing that can be played.
	KeepFetchUnusable
	// KeepFetchIncomplete: the NZB leaves out too many articles, or its
	// articles are known to be gone.
	KeepFetchIncomplete
)

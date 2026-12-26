package core

import (
	"context"
	"errors"
	"time"
)

// KeepReview is one Keep search with what its ranking ruled out, for an
// owner who asks to see the releases Keep considered.
type KeepReview struct {
	// Eligible is exactly what the same search gives the matcher, in its
	// order.
	Eligible []Release
	// Steps has the place of each eligible release in the profile's quality
	// order: higher is better, and equal means the profile sees no difference.
	Steps []int
	// RuledOut are the other torrents in the order the release console
	// lists them: those ranking accepted but Keep would not take, then
	// ranking's rejections by score.
	RuledOut []KeepRuledOut
	// Unlisted counts ruled-out torrents the search could not explain.
	Unlisted int
	// NonTorrents counts the other protocols, removed before ranking, while
	// Keep takes torrents only.
	NonTorrents int
	// Strict reports a strict pin: it was the only candidate and no source
	// was asked. It is set even when the pin itself was refused.
	Strict bool
	// IndexerRows counts the releases of Keep's protocols the indexer search itself returned,
	// taken before library, vault, attached or local rows are added, and
	// reported only when the search reached a verdict: a search withheld
	// for missing evidence, or one with a strict pin, reports zero.
	IndexerRows int
	// Ranked reports that what the search found was ranked, be it nothing:
	// no strict pin chose, and nothing the ranking needs was missing.
	Ranked bool
	// Silent reports that none of the sources that the title's profile may use answered,
	// though others may have: a season is searched for episodes of several profiles at once.
	Silent bool
	// Answers is what these sources did, of one search for several profiles; nil when nobody
	// was asked.
	Answers *SourceAnswers `json:"-"`
}

// KeepRound is what a version of a kept title asks of the search that its versions share
// (resolver.Service.ReviewVersionForKeep).
type KeepRound struct {
	KeepAsker
	// Now is the time of the search. Since is when a person pressed for it, zero if none did: an
	// answer has to be younger.
	Now, Since time.Time
	// Due are the other versions that are to be searched for now, and Beside those that wait
	// for their next search: nobody is asked for them.
	Due, Beside []KeepVersion
	// Held: nobody may be asked now, so it is an answer that is held already or none
	// (ErrKeepRoundOver).
	Held bool
}

// KeepVersion is another version in a KeepRound.
type KeepVersion struct {
	KeepAsker
	List  bool      // nobody waits for it (WithListSearch)
	Since time.Time // as of KeepRound
}

// KeepAnswer is what a version of a kept title has of such a search.
type KeepAnswer struct {
	KeepReview
	// Asked: the sources were asked now. Else the answer was held, or a strict pin needs none.
	Asked bool
	// Serves are the versions of KeepRound.Due and Beside that have their answer with that, if
	// the sources were asked now.
	Serves []KeepAsker
	// Read is the review of any of these by the same answer. It asks nobody, and fails with
	// ErrKeepRoundOver once the answer holds no more: the settings were saved, for example.
	Read func(ctx context.Context, t *Title, as KeepAsker) (KeepReview, error)
}

// ErrKeepRoundOver says that no answer for the version is held.
var ErrKeepRoundOver = errors.New("no search for the versions of the title answers for this one")

// KeepReviewVerdict is what a review's search lets it store.
type KeepReviewVerdict uint8

const (
	KeepReviewComplete KeepReviewVerdict = iota // store; the search was complete
	KeepReviewPartial                           // store, marked partial; incomplete with indexer rows
	KeepReviewPinned                            // store nothing: a strict pin chooses
	KeepReviewNoAnswer                          // store nothing: incomplete with no indexer row
	KeepReviewFailed                            // store nothing: the search failed outright
)

// Verdict is the one rule for what a review stores. The stored list is a
// snapshot of what Keep's search currently considers available, and the
// review trusts the search's own completeness verdict exactly as the
// matcher does: a complete search replaces the list, even with nothing; an
// incomplete one that found no torrent from an indexer stores nothing and
// keeps the previous snapshot; an incomplete one with indexer rows is
// stored as partial. A strict pin comes first; any other error stores
// nothing.
func (r KeepReview) Verdict(err error) KeepReviewVerdict {
	switch {
	case r.Strict:
		return KeepReviewPinned
	case err != nil && !errors.Is(err, ErrSourceUnavailable):
		return KeepReviewFailed
	case err != nil && r.IndexerRows == 0:
		return KeepReviewNoAnswer
	case err != nil:
		return KeepReviewPartial
	}
	return KeepReviewComplete
}

// KeepRuledOut is a torrent Keep would not take and why.
type KeepRuledOut struct {
	Release Release
	Reason  KeepReason
}

// KeepReason says in one code why Keep would not take a release. The codes
// are the only reasons that leave the server; KeepNotEligible stands in for
// any other.
type KeepReason string

const (
	KeepResolutionBelow   KeepReason = "resolution_below"
	KeepResolutionAbove   KeepReason = "resolution_above"
	KeepQualityExcluded   KeepReason = "quality_excluded"
	KeepSize              KeepReason = "size"
	KeepCamScreener       KeepReason = "cam_screener"
	KeepHardcodedSubs     KeepReason = "hardcoded_subs"
	KeepBlockedFormat     KeepReason = "blocked_format"
	KeepReleasePreference KeepReason = "release_preference"
	KeepBlockedTermGroup  KeepReason = "blocked_term_group"
	KeepAudioLanguage     KeepReason = "audio_language"
	KeepAudioUnverified   KeepReason = "audio_unverified"
	KeepLanguage          KeepReason = "language"
	KeepFallbackOnly      KeepReason = "fallback_only"
	KeepBelowMinimumScore KeepReason = "below_minimum_score"
	KeepTitleMismatch     KeepReason = "title_mismatch"
	KeepEpisodeMismatch   KeepReason = "episode_mismatch"
	KeepYearMismatch      KeepReason = "year_mismatch"
	KeepAirDate           KeepReason = "air_date"
	KeepRuntime           KeepReason = "runtime"
	KeepPostedEarly       KeepReason = "posted_early"
	KeepIdentityUncertain KeepReason = "identity_uncertain"
	KeepNotMedia          KeepReason = "not_media"
	KeepPassworded        KeepReason = "passworded"
	KeepSample            KeepReason = "sample"
	KeepMarkedBad         KeepReason = "marked_bad"
	KeepTitleBlocked      KeepReason = "title_blocked"
	KeepNoInfoHash        KeepReason = "no_info_hash"
	KeepSourceNotAllowed  KeepReason = "source_not_allowed"
	KeepNotEligible       KeepReason = "not_eligible"
)

// keepReasons maps each known code to whether an owner's choice could
// ever override it (soft: a profile preference) or never (hard: the
// release may be the wrong title, unusable or refused by the owner).
var keepReasons = map[KeepReason]bool{
	KeepResolutionBelow: true, KeepResolutionAbove: true, KeepQualityExcluded: true, KeepSize: true,
	KeepCamScreener: true, KeepHardcodedSubs: true, KeepBlockedFormat: true, KeepReleasePreference: true,
	KeepBlockedTermGroup: true, KeepAudioLanguage: true, KeepAudioUnverified: true, KeepLanguage: true,
	KeepFallbackOnly: true, KeepBelowMinimumScore: true, KeepSourceNotAllowed: true,
	KeepTitleMismatch: false, KeepEpisodeMismatch: false, KeepYearMismatch: false, KeepAirDate: false,
	KeepRuntime: false, KeepPostedEarly: false, KeepIdentityUncertain: false, KeepNotMedia: false,
	KeepPassworded: false, KeepSample: false, KeepMarkedBad: false, KeepTitleBlocked: false,
	KeepNoInfoHash: false, KeepNotEligible: false,
}

// Known returns r when it is a known code, else KeepNotEligible.
func (r KeepReason) Known() KeepReason {
	if _, ok := keepReasons[r]; ok {
		return r
	}
	return KeepNotEligible
}

// Soft reports a known profile preference an owner's choice could
// override. An unknown code is hard.
func (r KeepReason) Soft() bool {
	return keepReasons[r]
}

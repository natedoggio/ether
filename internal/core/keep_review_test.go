package core

import (
	"errors"
	"testing"
)

// Every code is known and classed: a hard reason can never be overridden by
// an owner's choice, a soft one is a profile preference.
func TestKeepReasonClasses(t *testing.T) {
	soft := map[KeepReason]bool{
		KeepResolutionBelow: true, KeepResolutionAbove: true, KeepQualityExcluded: true, KeepSize: true,
		KeepCamScreener: true, KeepHardcodedSubs: true, KeepBlockedFormat: true, KeepReleasePreference: true,
		KeepBlockedTermGroup: true, KeepAudioLanguage: true, KeepAudioUnverified: true, KeepLanguage: true,
		KeepFallbackOnly: true, KeepBelowMinimumScore: true,
		KeepTitleMismatch: false, KeepEpisodeMismatch: false, KeepYearMismatch: false, KeepAirDate: false,
		KeepRuntime: false, KeepPostedEarly: false, KeepIdentityUncertain: false, KeepNotMedia: false,
		KeepPassworded: false, KeepSample: false, KeepMarkedBad: false, KeepTitleBlocked: false,
		KeepNoInfoHash: false, KeepNotEligible: false,
	}
	if len(soft) != len(keepReasons) {
		t.Fatalf("%d codes classed here, %d known", len(soft), len(keepReasons))
	}
	for code, want := range soft {
		if code.Known() != code || code.Soft() != want {
			t.Errorf("%q: known %q soft %v", code, code.Known(), code.Soft())
		}
	}
	for _, unknown := range []KeepReason{"", "title mismatch (parsed x)", "Resolution_Below"} {
		if unknown.Known() != KeepNotEligible || unknown.Soft() {
			t.Errorf("%q passed as known or soft", unknown)
		}
	}
}

func TestKeepReviewVerdict(t *testing.T) {
	gap := &KeepGapError{Err: ErrSourceUnavailable}
	for _, tc := range []struct {
		name   string
		review KeepReview
		err    error
		want   KeepReviewVerdict
	}{
		{"strict pin, even refused", KeepReview{Strict: true, IndexerRows: 2}, ErrSourceUnavailable, KeepReviewPinned},
		{"failed outright", KeepReview{IndexerRows: 2}, errors.New("deadline"), KeepReviewFailed},
		{"complete and empty", KeepReview{}, nil, KeepReviewComplete},
		{"complete with rows", KeepReview{IndexerRows: 2}, nil, KeepReviewComplete},
		{"incomplete, no indexer row", KeepReview{}, ErrSourceUnavailable, KeepReviewNoAnswer},
		{"incomplete, library rows only", KeepReview{Eligible: []Release{{ID: "local"}}}, ErrSourceUnavailable, KeepReviewNoAnswer},
		{"gap, no indexer row", KeepReview{}, gap, KeepReviewNoAnswer},
		{"incomplete with indexer rows", KeepReview{IndexerRows: 1}, ErrSourceUnavailable, KeepReviewPartial},
		{"gap with indexer rows", KeepReview{IndexerRows: 1}, gap, KeepReviewPartial},
	} {
		if got := tc.review.Verdict(tc.err); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

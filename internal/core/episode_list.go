package core

import "time"

// EpisodeList is what the catalogue has stored of a show's episodes, in the
// order the household sees the show in. What is not stored is not known.
type EpisodeList struct {
	Show  RatingKey
	Title string
	Year  int
	Order EpisodeOrder
	Ended bool // the provider says that no more episodes come
	// Listed: the show's own list of seasons was loaded, and no season it
	// counts is missing from Seasons.
	Listed bool
	// Seasons and Episodes are in ascending order. A season that is known but
	// was never loaded has no episodes. Both are empty for a show of which
	// nothing was loaded.
	Seasons  []ListedSeason
	Episodes []ListedEpisode
	Same     []SameEpisode
}

// SameEpisode is an episode of another provider's order of a show that is proven to
// be one of the order the show is in: the one with the id Is, which is at Key there.
// That says nothing of any other episode that is at Key by now. ID is the other
// provider's own; one that gives none here has the key its order has the episode at in
// Was.
type SameEpisode struct {
	By       MetadataSourceID
	ID, Is   int64
	Was, Key RatingKey
}

// ListedSeason is a season the catalogue knows of.
type ListedSeason struct {
	Season int
	Count  int  // the episodes its provider says it has; 0 unknown
	Whole  bool // it was loaded to the end, Count is known, and as many episodes are stored
	// Empty: it was loaded, and its provider has no episode of it yet, as of one that
	// was only announced. That is not Whole: a list can lack them by mistake.
	Empty bool
}

// AllThere reports whether all regular seasons are, so that an episode which none of
// them has is nowhere: the provider's own list of seasons is known (listed), and each is
// whole or has nothing yet.
func AllThere(listed bool, seasons []ListedSeason) bool {
	regular := false
	for _, s := range seasons {
		if s.Season > 0 && !s.Whole && !s.Empty {
			return false
		}
		regular = regular || s.Season > 0 && s.Whole
	}
	return listed && regular
}

// ListedEpisode is a stored episode. Absolute is 0 if its order has none.
type ListedEpisode struct {
	Key                       RatingKey
	IDs                       IDs // its providers' own
	Season, Episode, Absolute int
	Title                     string    // as this order names it
	AirDate                   time.Time // zero: no date is known
	Unread                    bool      // it has a date, which could not be read
	PlayableAt                time.Time // when a playable release was first recorded; zero: never
	Manual                    bool      // entered by hand
	Beside                    bool      // a special that the order does not have (Title.Beside)
}

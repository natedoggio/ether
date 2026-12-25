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
// be the one at Key in the order the show is in. ID is that provider's own; a
// provider that gives none here has the key its order has the episode at in Was.
type SameEpisode struct {
	By       MetadataSourceID
	ID       int64
	Was, Key RatingKey
}

// ListedSeason is a season the catalogue knows of.
type ListedSeason struct {
	Season int
	Count  int  // the episodes its provider says it has; 0 unknown
	Whole  bool // it was loaded to the end, Count is known, and as many episodes are stored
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
}

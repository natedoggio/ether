package core

import "errors"

// WatchlistSnapshot describes one source read. Titles are in upstream order.
// Observed counts upstream entries before filtering and catalogue resolution.
type WatchlistSnapshot struct {
	Titles   []Title
	Observed int
	Complete bool
	// Unsaid: it is empty, or nothing on it can be used, and the source did not say that it
	// is empty, with a count of none. That can be a fault, so only a person who asks for it
	// empties a list by it.
	Unsaid bool
	// Capped marks a valid prefix that can refresh observed titles.
	Capped bool
}

// Finish says of a list that was read to where it ends whether that is all of it
// (ListCount). Its titles were looked up. One with gaps can add titles and takes none away, as a prefix does. name
// is what an error calls it.
func (s *WatchlistSnapshot) Finish(name string, count *ListCount) error {
	end, why := count.End()
	if end == ListWhole && NothingUsable(len(s.Titles), count.Entries()-count.Other) {
		end = ListSilent
	}
	if end == ListUnsure {
		return errors.New(name + " could not be read in full: " + why)
	}
	s.Capped, s.Unsaid = end == ListGaps, end == ListSilent
	s.Complete = !s.Capped
	return nil
}

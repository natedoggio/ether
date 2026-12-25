package core

// WatchlistSnapshot describes one source read. Titles are in upstream order.
// Observed counts upstream entries before filtering and catalogue resolution.
type WatchlistSnapshot struct {
	Titles   []Title
	Observed int
	Complete bool
	// Unsaid: it is empty, and the source did not say that it is, with a count of none.
	// That can be a fault, so only a person who asks for it empties a list by it.
	Unsaid bool
	// Capped marks a valid prefix that can refresh observed titles.
	Capped bool
}

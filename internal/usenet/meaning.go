package usenet

import "errors"

// meaning is what the answer of one provider to a request for an article says of it.
type meaning int

const (
	saysNothing meaning = iota // it could not tell
	saysAbsent                 // it does not have the article, and can still get it
	saysDamaged                // it sent something that is no such article: that never gets better
)

// meaningOf is the one rule for that.
func meaningOf(err error) meaning {
	switch {
	case errors.Is(err, ErrCorrupt), errors.Is(err, errArticleSlotMismatch):
		return saysDamaged
	case errors.Is(err, ErrNoSuchArticle):
		return saysAbsent
	}
	return saysNothing
}

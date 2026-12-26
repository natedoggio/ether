package core

import (
	"context"
	"database/sql"
	"errors"
)

// ErrKeepGrabbed refuses a second Keep download of a release: a receipt
// says Keep downloaded it before, or may have.
var ErrKeepGrabbed = errors.New("Keep already downloaded this release from this indexer")

// KeepGrab is Keep's receipt for one NZB download. An indexer client sends a
// download for Keep only with one in its context, and at most one request
// for it. The client must have a database.
type KeepGrab interface {
	// Depart records that the download is about to leave, for every identity
	// the release has at the indexer. It runs in the transaction that charges
	// the download, right before the request, so after a crash both are there
	// or neither. It returns ErrKeepGrabbed when one of the identities has a
	// receipt. It works once; the next attempt needs a new KeepGrab, also when
	// this one did not leave.
	Depart(ctx context.Context, tx *sql.Tx, indexerID string, releaseIDs []string) error
	// Unattended reports whether nobody waits for what it is for: then it leaves the last part of
	// Keep's day at the indexer to what people wait for (UnattendedShare).
	Unattended() bool
	// Return takes the record back, in the transaction that gives the charge
	// back: the request never left.
	Return(ctx context.Context, tx *sql.Tx) error
}

type keepGrabKey struct{}

// WithKeepGrab allows one NZB download for Keep under ctx.
func WithKeepGrab(ctx context.Context, g KeepGrab) context.Context {
	return context.WithValue(ctx, keepGrabKey{}, g)
}

// KeepGrabFrom is the receipt ctx carries, or nil.
func KeepGrabFrom(ctx context.Context) KeepGrab {
	g, _ := ctx.Value(keepGrabKey{}).(KeepGrab)
	return g
}

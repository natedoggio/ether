package keep

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
)

var ErrForbidden = errors.New("keep: permission denied")

// Principal comes from console authentication. The zero role grants nothing.
type Principal struct {
	ID    int64
	Owner bool
	Role  admins.Role
}

func (p Principal) allows(permission string) bool {
	return p.Owner || p.ID > 0 && p.Role.Has(permission)
}

func (p Principal) reason() Reason {
	return Reason{Reason: "owner", Source: strconv.FormatInt(p.ID, 10)}
}

// ProfileFor resolves the effective library profile for a principal and title.
// An empty result requests fallback to the home profile (user ID zero).
type ProfileFor func(context.Context, int64, core.RatingKey) (string, error)

type Service struct {
	Store      *Store
	ProfileFor ProfileFor
	// Configured is the current credential fingerprint of each enabled
	// debrid provider, read for each page (Evidence.Configured).
	Configured func() map[string]string
	// Titles names catalogued titles from the local mirror; optional.
	Titles func(context.Context, []core.RatingKey) ([]core.Title, error)
	// CatalogTitle, Review and Holdings serve a candidate review (candidates.go):
	// the catalogued title, Keep's own search with what it ruled out, and
	// one reading of the accounts. Without CatalogTitle or Review a review fails.
	CatalogTitle func(context.Context, core.RatingKey) (*core.Title, error)
	Review       func(context.Context, *core.Title, string) (core.KeepReview, error)
	Holdings     Holdings
	// Work admits a review to the server's lifetime work: shutdown cancels
	// it and waits for it, and admits none after it begins. Nil runs a
	// review detached (tests).
	Work func(context.Context) (context.Context, func(), bool)
}

// Keep records the wish and, for a film or episode, its first job atomically.
// Show expansion will enqueue episodes together after catalogue resolution.
func (s Service) Keep(ctx context.Context, p Principal, key core.RatingKey) (Keep, error) {
	if !p.allows("sources.manage") {
		return Keep{}, ErrForbidden
	}
	k := Keep{TitleKey: key, Scope: ScopeTitle, Slot: AutoSlot}
	switch key.Kind() {
	case core.KindShow:
		k.Scope = ScopeShow
		k.Monitor = []byte(`{"seasons":"all","future":true}`)
	case core.KindMovie, core.KindEpisode:
	default:
		return Keep{}, errors.New("keep: expected a film, episode or show")
	}
	existing, err := s.Store.addExisting(ctx, k, p.reason())
	if !errors.Is(err, ErrNotFound) {
		return existing, err
	}
	// Resolve outside the write transaction. If another first press wins
	// meanwhile, the upsert below preserves its settings.
	profile, err := s.ProfileFor(ctx, p.ID, key)
	if err == nil && profile == "" && p.ID != 0 {
		profile, err = s.ProfileFor(ctx, 0, key)
	}
	if err != nil {
		return Keep{}, err
	}
	if profile == "" {
		return Keep{}, errors.New("keep: missing home profile")
	}
	k.Profile = profile
	return s.Store.add(ctx, k, p.reason(), rand.Text())
}

// Unkeep returns true only when the last reason was removed.
func (s Service) Unkeep(ctx context.Context, p Principal, id int64) (bool, error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	return s.Store.RemoveReason(ctx, id, p.reason())
}

// ConfirmAccountLoss accepts the current missing set for this freeze.
// A positive sighting clears the outstanding negative before confirmation.
func (s Service) ConfirmAccountLoss(ctx context.Context, p Principal, fp string, at time.Time) error {
	if !p.Owner {
		return ErrForbidden
	}
	if fp == "" || at.IsZero() {
		return ErrStale
	}
	return s.Store.tx(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.ExecContext(ctx, `DELETE FROM keep_account_freezes WHERE account_fp=? AND frozen_at=?`, fp, ms(at))); err != nil {
			return err
		}
		now, err := s.Store.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE keep_routes SET `+markGone+`,updated_at=? WHERE `+missingRoutes, ms(now), ms(now), fp); err != nil {
			return err
		}
		return s.Store.evidence(ctx, tx, "")
	})
}

package debrid

import (
	"context"
	"errors"
	"slices"
	"strings"
)

// Keep's protection of provider items it holds or may hold. The removal
// rule asks it before any automatic delete leaves, on standalone servers
// as in a cluster; debrid knows nothing of Keep's records, only the
// answer. With no protection installed every removal behaves as before.

// KeepRemoval names an item the removal rule is about to delete.
type KeepRemoval struct {
	// ClaimID is the claims record row of the add whose own item this is:
	// an add's protection of its own failed trial is not a reason to keep
	// it.
	ClaimID      string
	ProviderID   string
	CredentialFP string // the account's credential fingerprint (claims account_fp)
	InfoHash     string // lower case
	ItemID       string
	// OnAccount are the configured providers on the same account (the
	// item's provider first); Configured every configured provider, or nil
	// when the configuration is not known. Keep evidence under a provider
	// id that is not configured cannot be mapped to an account and counts
	// for every one.
	OnAccount, Configured []string
}

// KeepProtected reports whether Keep holds the item or may hold it (an
// add not settled yet). An error, a panic or a slow answer cut by ctx
// keeps the item.
type KeepProtected func(ctx context.Context, item KeepRemoval) (bool, error)

// SetKeepProtected installs Keep's protection (nil removes it). Install
// it through Options.KeepProtected to cover the startup cleanup too.
func (s *Service) SetKeepProtected(fn KeepProtected) {
	if fn == nil {
		s.keepProtected.Store(nil)
		return
	}
	s.keepProtected.Store(&fn)
}

func (s *Service) keepProtection() KeepProtected {
	if s == nil {
		return nil
	}
	if fn := s.keepProtected.Load(); fn != nil {
		return *fn
	}
	return nil
}

// keepProtects is the one decision on Keep's protection: the item is
// deleted only when the protection answered "not held" with no error and
// no panic, and the decision's ctx was alive before and after it asked.
// The protection runs on its own goroutine, so a protection that ignores
// cancellation never holds the decision (or Close) past ctx. It is asked
// last in recheck, after the delete's own record committed.
func (a *claimAttempt) keepProtects(ctx context.Context, id string) bool {
	s := a.scope
	fn := s.svc.keepProtection()
	if fn == nil {
		return false
	}
	// Keep must be able to see the delete (RemovalStarted): a kind it
	// does not read keeps the item.
	a.mu.Lock()
	kind := a.itemKind
	a.mu.Unlock()
	if ctx.Err() != nil || id == "" || s.accountFP == "" || s.svc.db == nil || !slices.Contains(removalItemKinds, any(kind)) {
		return true
	}
	on, ids, known := s.svc.adoptionScope(s.accountFP, s.providerID)
	if !known {
		ids = nil
	}
	item := KeepRemoval{ClaimID: a.id, ProviderID: s.providerID, CredentialFP: s.accountFP, InfoHash: strings.ToLower(s.hash),
		ItemID: id, OnAccount: on, Configured: ids}
	type answer struct {
		protected bool
		err       error
	}
	got := make(chan answer, 1)
	go func() {
		var protected bool
		err := callGuarded(func() (err error) {
			protected, err = fn(ctx, item)
			return err
		})
		got <- answer{protected, err}
	}()
	var ans answer
	select {
	case ans = <-got:
	case <-ctx.Done():
		ans.err = ctx.Err()
	}
	if ans.err == nil {
		ans.err = ctx.Err()
	}
	if ans.err != nil {
		if l := s.svc.log; l != nil {
			l.Warn("debrid: item kept on the account (Keep protection unreadable)", "provider", s.providerID, "item", id, "err", ans.err)
		}
		return true
	}
	return ans.protected
}

// Adopting an item a removal may be deleting (Keep's side, any node):
//
//  1. Keep commits a durable reference to the item, one its protection
//     reads for every removal: also for a removal by the claim of the add
//     that created the item. (The protection is told the removal's claim
//     and may exempt an add's ordinary record of its own item; it must
//     not exempt this reference.)
//  2. Then it reads RemovalStarted. False: the item is adopted. True or an
//     error: Keep does not adopt, and the reference never becomes a
//     holding (it is withdrawn, or left for a later pass).
//
// The removal's side: it commits its removing record, then asks the
// protection, then sends. Whichever of the two commits first is seen by
// the other's later read, so the item is never both deleted and adopted.
// Both may back off (the protection saw the reference, and Keep saw the
// record): the removal then settles the item kept, RemovalStarted reads
// false again, and Keep's next pass may adopt it.
//
// Both reads (the protection's read of Keep's rows, Keep's read of
// RemovalStarted) must be fresh statements run after the other side's
// commit, never inside an older transaction or snapshot. The current
// callers read with single autocommit statements; a caller holding a
// transaction open across these steps would break the protocol.
//
// Keep's safety rests on these two durable orders alone. A delete may
// still leave late (after Close began, or held after its last check); its
// record is then removing, so Keep does not adopt the item. Nothing but
// the decision that wrote a removing record may end it while that decision
// could still send (RecoverKeepRemovals waits keepRemovingAge). The in-memory
// take-up is not relied on: it may be lost, as for Play's own users.
//
// TakeUpItem is only a fast path within one process: it stops a delete of
// the item this process has pending, up to the check right before the
// request. It never waits. An empty account marks the item on every
// account (keeping too much is the safe side); an empty item marks
// nothing.
func (s *Service) TakeUpItem(credentialFP, itemID string) {
	s.takeUp(credentialFP, itemID)
}

// errRemovalQuery is a RemovalStarted call that cannot name one item.
var errRemovalQuery = errors.New("debrid: removal record not readable for this item")

// RemovalStarted reports, from what is committed, that a delete of the
// item on the account began or finished: a claim naming the item records
// it (a TorBox queued entry is named by its queue id). An unreadable
// answer, an empty account or item, or no database is an error and
// reports true: Keep then does not adopt.
func (s *Service) RemovalStarted(ctx context.Context, credentialFP, itemID string) (bool, error) {
	if s == nil || s.db == nil || credentialFP == "" || itemID == "" {
		return true, errRemovalQuery
	}
	var n int
	if err := s.db.QueryRowContext(ctx, removalStartedQuery, removalStartedArgs(credentialFP, itemID)...).Scan(&n); err != nil {
		return true, err
	}
	return n > 0, nil
}

// removalQueuedRows is a TorBox queued entry's claim, which names no item
// yet, spelled with literals as a partial index on it and every read of it
// must be: SQLite and PostgreSQL match a partial index only to the same
// literal terms.
const removalQueuedRows = `item_kind='queued' AND item_id=''`

// removalStartedQuery is one lookup on the item index per kind (and none),
// each an equality on the account, the kind and the id, and one for a
// TorBox queued entry by its queue id (alt_id). One lookup with the kinds
// as a list is not always bounded: PostgreSQL, without planner statistics,
// filters the list after reading every claim of the account.
var removalStartedQuery = `SELECT CASE WHEN ` + strings.Repeat(`EXISTS (SELECT 1 FROM debrid_claims WHERE account_fp=? AND item_kind=? AND item_id=? AND (remove_state=? OR removed_at>0))
 OR `, len(removalItemKinds)) + `EXISTS (SELECT 1 FROM debrid_claims WHERE account_fp=? AND ` + removalQueuedRows + ` AND alt_id=? AND (remove_state=? OR removed_at>0)) THEN 1 ELSE 0 END`

var removalItemKinds = []any{"", itemTorrent, itemQueued, itemTransfer, itemStream, itemPlugin}

func removalStartedArgs(credentialFP, itemID string) []any {
	var args []any
	for _, kind := range removalItemKinds {
		args = append(args, credentialFP, kind, itemID, removeStarting)
	}
	return append(args, credentialFP, itemID, removeStarting)
}

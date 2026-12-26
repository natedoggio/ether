package debrid

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// lastCheckTimeout bounds the reads of the last check before an add or a
// delete, which holds the account's slot.
const lastCheckTimeout = 2 * time.Second

// acquireKey is one torrent at one kind of provider. Which logins open the
// same account is not known, so they count as one.
type acquireKey struct{ kind, hash string }

// beginAcquire registers an acquisition of a torrent, before it looks for
// the item or waits for the account, until end is called. The owner's
// removal of that torrent and an acquisition of it, through any login, meet
// under one lock: a removal does not leave while one is registered
// (ownerSends), and an acquisition that comes after the delete left waits
// here until it is answered, a Play too. It could otherwise be given the
// item that is about to go. The delete has removalTimeout for its answer;
// the wait ends after that time by itself, as core.ErrWaitingForSlot. While a
// replaced copy is removed it is that at once: Ether itself wanted it gone, and
// no Play is to wait for that.
func (s *Service) beginAcquire(ctx context.Context, kind, hash string) (end func(), err error) {
	if hash == "" || !cleanupRemoves(kind) {
		return func() {}, nil
	}
	key := acquireKey{kind, torrentKey(hash)}
	var limit <-chan time.Time
	for {
		var gone chan struct{}
		alone := false
		s.playTrialsMu.Lock()
		for _, p := range s.pendingRemovals {
			if p.owner && p.sent && p.kind == key.kind && p.hash == key.hash {
				gone, alone = p.gone, p.alone
			}
		}
		if gone == nil {
			if s.acquiring == nil {
				s.acquiring = map[acquireKey]int{}
			}
			s.acquiring[key]++
			s.playTrialsMu.Unlock()
			return sync.OnceFunc(func() {
				s.playTrialsMu.Lock()
				defer s.playTrialsMu.Unlock()
				if s.acquiring[key]--; s.acquiring[key] == 0 {
					delete(s.acquiring, key)
				}
			}), nil
		}
		s.playTrialsMu.Unlock()
		if alone {
			return nil, errBeingRemoved
		}
		if limit == nil {
			t := time.NewTimer(removalTimeout)
			defer t.Stop()
			limit = t.C
		}
		select {
		case <-gone:
		case <-limit:
			return nil, errBeingRemoved
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

var errBeingRemoved = fmt.Errorf("debrid: the item is being removed: %w", core.ErrWaitingForSlot)

// acquisitions is how many acquisitions of a torrent are registered.
func (s *Service) acquisitions(kind, hash string) int {
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	return s.acquiring[acquireKey{kind, torrentKey(hash)}]
}

// claimAccountsQuery steps from one credential to the next on the index,
// past all claims of each.
const claimAccountsQuery = `WITH RECURSIVE logins(fp) AS (
 SELECT MIN(account_fp) FROM debrid_claims WHERE provider_kind=?
 UNION ALL SELECT (SELECT MIN(account_fp) FROM debrid_claims WHERE provider_kind=? AND account_fp>logins.fp) FROM logins WHERE logins.fp IS NOT NULL
) SELECT fp FROM logins WHERE fp IS NOT NULL`

// claimAccounts lists the credentials with claims on this kind of provider,
// removed ones included.
func (s *Service) claimAccounts(ctx context.Context, kind string) ([]any, error) {
	rows, err := s.db.QueryContext(ctx, claimAccountsQuery, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []any
	for rows.Next() {
		var account string
		if err := rows.Scan(&account); err != nil {
			return nil, err
		}
		out = append(out, account)
	}
	return out, rows.Err()
}

// The index is built after readiness. The reads are only slower until then.
func init() {
	store.Register("debrid", 14, `CREATE INDEX debrid_claims_kind ON debrid_claims(provider_kind, account_fp);`)
}

package debrid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// KeepFingerprint uses the account identity returned by the adapter.
// Skip reconciliation until the adapter has identified the account.
func (a Account) KeepFingerprint(cfg config.DebridProvider, lookupErr error) string {
	user := strings.TrimSpace(a.User)
	if lookupErr != nil || user == "" || user == "<nil>" {
		return ""
	}
	identity := "user\x00" + user
	sum := sha256.Sum256([]byte(cfg.Kind + "\x00" + identity))
	return hex.EncodeToString(sum[:])
}

// keepAccountNow asks the provider whose account e is, by a whole answer
// only. The caller holds the account's slot. "" is an account that cannot be
// identified.
func (s *Service) keepAccountNow(ctx context.Context, e *entry) (string, error) {
	began := s.now()
	ctx, whole := withKeepWhole(ctx)
	account, err := readProviderAccount(ctx, e.p, e.config().APIKey)
	if err == nil && !whole.complete() {
		err = ErrListIncomplete
	}
	user := account.KeepFingerprint(e.config(), err)
	e.keepKnown().belongs(user, began)
	return user, err
}

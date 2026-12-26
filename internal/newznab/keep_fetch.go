package newznab

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

// errNotNZB marks an answer that came whole and is no NZB.
var errNotNZB = errors.New("not an NZB")

// KeepMayFetch reports whether Keep may download r's NZB at all: from an
// indexer Ether asks itself, as it is configured now.
func (m *Manager) KeepMayFetch(r core.Release) bool {
	cl, r, ok := m.indexerUsenetRelease(r)
	return ok && cl.keepGrabSource(r)
}

// KeepPrivate reports whether r counts as private: its indexer is not a public
// site, as when its NZB is stored.
func (m *Manager) KeepPrivate(ctx context.Context, r core.Release) bool {
	cl, _, ok := m.indexerUsenetRelease(r)
	return ok && (cl.publicIndexer == nil || !cl.publicIndexer(ctx, cl.Config()))
}

// KeepLater is r with its GUID and link as they can be written down for a later
// download: without what gives access to the indexer, which is added again when it
// is asked. ok is false for a release Keep may not download, and for one at an
// address other than the indexer's own, which could carry anything. A GUID may be
// such an address if it has no place for a key: neither a query nor a user.
func (m *Manager) KeepLater(r core.Release) (_ core.Release, ok bool) {
	cl, r, ok := m.indexerUsenetRelease(r)
	if !ok || !cl.keepGrabSource(r) || r.NZBURL == "" {
		return r, false
	}
	u, err := url.Parse(r.NZBURL)
	if err != nil || !isSameOriginLink(cl.Config(), u, r.NZBURL) {
		return r, false
	}
	if id, err := url.Parse(r.GUID); err != nil && strings.Contains(r.GUID, "://") ||
		err == nil && (id.RawQuery != "" || id.User != nil) && !isSameOriginLink(cl.Config(), id, r.GUID) {
		return r, false
	}
	r.GUID, r.NZBURL = cl.StripLinkAuth(r.GUID), cl.StripLinkAuth(r.NZBURL)
	return r, true
}

// OfferOf is the indexer that lists the NZB r and the one name that it has there, without any key:
// its GUID as KeepLater writes it down, or if it has none its whole address, or its ID (of the
// pack that it is out of). What none of the indexers here lists is called as it says.
func (m *Manager) OfferOf(r core.Release) (indexerID, name string) {
	cl, bound, err := m.boundClient(r)
	if err != nil {
		return r.IndexerID, cmp.Or(r.GUID, r.NZBURL, nzbFlightKey(r))
	}
	if name = cl.StripLinkAuth(bound.GUID); name != "" {
		return bound.IndexerID, name
	}
	name = cl.StripLinkAuth(bound.NZBURL)
	if u, err := url.Parse(name); err == nil {
		if q, err := url.ParseQuery(u.RawQuery); err == nil {
			u.RawQuery = q.Encode() // in one order, with and without the key that was in it
			name = u.String()
		}
	}
	return bound.IndexerID, cmp.Or(name, nzbFlightKey(bound))
}

// KeepNames is the indexer r comes from and every name its receipts go by
// there; "" for a release Keep may not download.
func (m *Manager) KeepNames(r core.Release) (indexerID string, names []string) {
	cl, r, ok := m.indexerUsenetRelease(r)
	if !ok || !cl.keepGrabSource(r) {
		return "", nil
	}
	return cl.indexerID(), cl.nzbNames(r)
}

// StoredNZB is the key of r's NZB in the vault, "" when it is not there or
// cannot be used. It asks no indexer.
func (m *Manager) StoredNZB(ctx context.Context, r core.Release) (vault.Key, error) {
	if key := vault.KeyOf(r); key != "" || m.opts.Vault == nil {
		return key, nil
	}
	cl, r, ok := m.indexerUsenetRelease(r)
	if !ok {
		return "", nil
	}
	return m.storedOf(ctx, cl, r)
}

// storedOf is StoredNZB for a release as cl names it.
func (m *Manager) storedOf(ctx context.Context, cl *Client, r core.Release) (vault.Key, error) {
	aliases := cl.releaseAliases(r, cl.legacyNZBIDs(nzbReleaseIDs(r)))
	if known, ok := m.opts.Vault.(vault.AliasOutcomes); ok {
		k, found, err := known.ByAliases(ctx, aliases)
		if err != nil || !found || k.State != vault.OutcomeLive || k.DeadHere {
			return "", err
		}
		return k.Key, nil
	}
	for _, a := range aliases {
		if key, found, err := m.opts.Vault.ByAlias(ctx, a.Indexer, a.ID); err != nil || found {
			return key, err
		}
	}
	return "", nil
}

// StoredNZBs says of each of the releases whether StoredNZB would find its NZB. It asks the vault
// for all of them together.
func (m *Manager) StoredNZBs(ctx context.Context, rels []core.Release) ([]bool, error) {
	out := make([]bool, len(rels))
	known, ok := m.opts.Vault.(vault.AliasPage)
	if !ok {
		for i, r := range rels {
			key, err := m.StoredNZB(ctx, r)
			if err != nil {
				return nil, err
			}
			out[i] = key != ""
		}
		return out, nil
	}
	var asks []vault.Alias
	of := make([][]vault.Alias, len(rels))
	for i, r := range rels {
		if out[i] = vault.KeyOf(r) != ""; out[i] {
			continue
		}
		if cl, r, ok := m.indexerUsenetRelease(r); ok {
			of[i] = cl.releaseAliases(r, cl.legacyNZBIDs(nzbReleaseIDs(r)))
			asks = append(asks, of[i]...)
		}
	}
	if len(asks) == 0 {
		return out, nil
	}
	stored, err := known.PlayableUnder(ctx, asks)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i] = out[i] || slices.ContainsFunc(of[i], func(a vault.Alias) bool { return stored[a] != "" })
	}
	return out, nil
}

// FetchForKeep downloads r's NZB into the vault. ctx carries the receipt
// (core.WithKeepGrab) in a Keep lane.
func (m *Manager) FetchForKeep(ctx context.Context, r core.Release) (vault.Key, error) {
	client, own, ok := m.indexerUsenetRelease(r)
	if !ok || !client.keepGrabSource(own) {
		return "", fmt.Errorf("newznab: Keep downloads nothing from this source: %w", core.ErrNotAvailable)
	}
	if until := client.keepPausedUntil(); !until.IsZero() {
		return "", &keepPausedError{until}
	}
	body, err := m.FetchNZB(ctx, r)
	if err != nil {
		if authRefused(err) {
			client.pauseKeep()
		}
		return "", err
	}
	key, err := m.StoredNZB(ctx, r)
	if err != nil || key != "" {
		return key, err
	}
	// The download is spent: store it before it is lost.
	cl, r, ok := m.indexerUsenetRelease(r)
	if !ok {
		return "", vault.ErrPayloadMissing
	}
	if err := cl.keepNZB(keepGrabContext(ctx), r, body); err != nil {
		return "", err
	}
	if key, err = m.StoredNZB(ctx, r); err == nil && key == "" {
		err = vault.ErrPayloadMissing
	}
	return key, err
}

// KeepIndexers is the indexers that Keep can download NZBs from, and which of them give none
// now to a job that somebody waits for, or to one that nobody does (keep.Job.Unattended),
// whose part of the day is the smaller one. It asks none of them: it is what FetchForKeep
// would be refused for here, but for what is about one release.
func (m *Manager) KeepIndexers(ctx context.Context, unattended bool) map[string]core.KeepIndexer {
	of := map[string]core.KeepIndexer{}
	for _, cl := range m.Clients() {
		if cfg := cl.Config(); cfg.Enabled && listsNZBs(cfg) {
			until, never := cl.keepClosed(ctx, unattended)
			of[cl.indexerID()] = core.KeepIndexer{Until: until, Never: never}
		}
	}
	return of
}

// keepClosed is until when c gives such a job nothing, zero for now, and whether its limits leave
// it nothing on any day. What cannot be read is left to the download.
func (c *Client) keepClosed(ctx context.Context, unattended bool) (until time.Time, never bool) {
	asks := &keepGrabRequest{unattended: unattended}
	ctx = context.WithValue(keepGrabContext(ctx), keepGrabRequestKey{}, asks)
	now := c.now()
	until = c.keepPausedUntil()
	if at, err := c.rateLimitUntil(ctx); err == nil {
		until = later(until, at)
	}
	var policy *core.KeepPolicyError
	limit, total, background, err := c.budgetLimits(ctx, "grab")
	if errors.As(err, &policy) {
		return time.Time{}, true
	}
	if err == nil {
		if snap, err := c.budgetSnapshot(ctx, c.quotaEndpoint(), now); err == nil {
			cfg := c.Config()
			if _, _, spent := refusedBy(ctx, cfg, "grab", requestCeilings("grab", limit, total), background, snap); spent {
				if _, half, limited := keepHalf(cfg, snap, "grab"); limited && asks.share(half) == 0 {
					return time.Time{}, true
				}
				until = later(until, nextBudgetDay(now))
			}
		}
	}
	if !until.After(now) {
		return time.Time{}, false
	}
	return until, false
}

// keepAuthPause is how long Keep downloads nothing from an indexer that turned
// its key away: every other release would be turned away as well, and perhaps
// be counted.
const keepAuthPause = 30 * time.Minute

// keepPause is such a pause, for the address and key it was met with.
type keepPause struct {
	until    time.Time
	url, key string
}

type keepPausedError struct{ until time.Time }

func (e *keepPausedError) Error() string {
	return "newznab: the indexer refused Ether's key just now, and Keep waits"
}

func (c *Client) pauseKeep() {
	cfg := c.Config()
	c.keepPause.Store(&keepPause{c.now().Add(keepAuthPause), cfg.URL, cfg.APIKey})
}

// keepPausedUntil is zero when Keep may ask.
func (c *Client) keepPausedUntil() time.Time {
	p, cfg := c.keepPause.Load(), c.Config()
	if p == nil || p.url != cfg.URL || p.key != cfg.APIKey || !c.now().Before(p.until) {
		return time.Time{}
	}
	return p.until
}

// authRefused reports that the indexer turned Ether's key away.
func authRefused(err error) bool {
	var api *APIError
	return errors.Is(err, core.ErrSourceAuth) || errors.As(err, &api) && (api.HTTPStatus == http.StatusUnauthorized || api.HTTPStatus == http.StatusForbidden)
}

// KeepFetchEnd is what err of FetchForKeep says of the release. sent: the
// request left, by its own receipt. until is when it may be asked for again,
// zero when that is not known.
func (m *Manager) KeepFetchEnd(err error, sent bool) (end core.KeepFetchEnd, until time.Time) {
	var share *core.KeepShareError
	var policy *core.KeepPolicyError
	var refusal *GrabRefusal
	var api *APIError
	until = core.SourceRetryAt(err)
	if errors.As(err, &refusal) {
		until = refusal.RetryAt
	}
	errors.As(err, &api)
	status := 0
	if api != nil {
		status = api.HTTPStatus
	}
	if refusal != nil {
		status = max(status, refusal.HTTPStatus)
	}
	var paused *keepPausedError
	switch {
	case err == nil:
		return core.KeepFetchSaved, time.Time{}
	case sent && status >= http.StatusInternalServerError:
		// Whoever sent it, the indexer behind may have counted the download.
		// What it says besides is no promise that it did not.
		return core.KeepFetchUnclear, time.Time{}
	case errors.As(err, &paused):
		return core.KeepFetchDay, paused.until
	case errors.Is(err, nzb.ErrTooManyMissingPieces):
		return core.KeepFetchIncomplete, time.Time{}
	case errors.Is(err, core.ErrNotMediaFile): // before the rejection it is stored as
		return core.KeepFetchUnusable, time.Time{}
	case errors.Is(err, core.ErrReleaseRejected), errors.Is(err, vault.ErrDead):
		return core.KeepFetchIncomplete, time.Time{}
	case errors.As(err, &share):
		return core.KeepFetchDay, share.Until
	case errors.As(err, &policy):
		return core.KeepFetchNever, time.Time{}
	case sent && (authRefused(err) || refusal != nil):
		return core.KeepFetchOnceMore, until
	case !sent:
		// Not known, switched off, removed by the owner, or not for Keep.
		if refusal == nil && (errors.Is(err, core.ErrForegroundOnly) || errors.Is(err, core.ErrNotAvailable) || errors.Is(err, vault.ErrNotFound)) {
			return core.KeepFetchNever, time.Time{}
		}
		return core.KeepFetchLater, until
	case !until.IsZero() || errors.Is(err, core.ErrBudgetExhausted):
		return core.KeepFetchLater, until
	case api != nil, errors.Is(err, errNotNZB):
		return core.KeepFetchRefused, time.Time{}
	}
	return core.KeepFetchUnclear, time.Time{}
}

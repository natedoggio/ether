package newznab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

// A Keep download differs from one for playback in five ways:
//
//   - It leaves only with a receipt (core.KeepGrab), and the receipt and the
//     charge are one write right before the request. There is no lease that
//     could run out after a crash and give a spent download back.
//   - It is one request. Nothing is asked again under another path, no
//     address twice, and nothing over a reused connection, where net/http
//     repeats a GET by itself when the server hangs up. Over HTTP/2 it still
//     repeats what the server says it did not process.
//   - It goes only to an indexer this client talks to itself. A source with a
//     transport of its own may need several requests for one charge, and the
//     document of a source plugin has one flight for everybody, where
//     playback would wait for Keep.
//   - It is not sent while anybody else downloads the same release.
//   - Its failures say nothing to playback: no refusal and no failed store is
//     remembered for the release.

// keepGrabContext makes a Keep download background work for Keep, whichever
// Keep mark and purpose it came with, and it stays that if a Play joins the
// caller's work later. Every ceiling, exemption and count reads these marks.
func keepGrabContext(ctx context.Context) context.Context {
	return core.WithoutExplicitPlay(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep))
}

// keepGrabFor is Keep's NZB download that a request of this kind belongs to, or
// nil. A torrent file for Keep is counted as a grab too, but has no receipt:
// it is not one of these, and no rule here is for it.
func keepGrabFor(ctx context.Context, kind string) *keepGrabRequest {
	if kind != "grab" {
		return nil
	}
	g, _ := ctx.Value(keepGrabRequestKey{}).(*keepGrabRequest)
	return g
}

// keepGrabSource reports whether Keep may download r here at all, as the
// indexer is configured now.
func (c *Client) keepGrabSource(r core.Release) bool {
	cfg := c.Config()
	return c.db != nil && cfg.Enabled && !cfg.UsesBackend() && !isPluginSearchNZB(r)
}

var (
	// errKeepGrabHeld marks every error of a Keep download that did not depart.
	errKeepGrabHeld       = errors.New("newznab: Keep's download was not sent")
	errKeepGrabAskedAgain = errors.New("the indexer sent Keep's download back to an address it had asked")
	errNZBUnderWay        = fmt.Errorf("the release is being downloaded already: %w", core.ErrIndexerHostBusy)
)

// keepGrabRequest is the download a receipt is for.
type keepGrabRequest struct {
	receipt    core.KeepGrab // nil when it is only asked whether one could leave (keepClosed)
	unattended bool          // then: nobody waits for what it would get
	release    core.Release
	ids        []string // every name of the release at this indexer
	departed   bool
}

// share is what of Keep's share of the day the download may use, as its receipt says. If Keep has
// one download a day, that is for what people wait for.
func (g *keepGrabRequest) share(half int) int {
	unattended := g.unattended
	if g.receipt != nil {
		unattended = g.receipt.Unattended()
	}
	if unattended {
		return core.UnattendedShare(half)
	}
	return half
}

type keepGrabRequestKey struct{}

// nzbByGUID asks an indexer for the NZB with this GUID, and nzbLinkGUID is the
// GUID a link asks this indexer for.
func nzbByGUID(guid string) url.Values { return url.Values{"t": {"get"}, "id": {guid}} }

func (c *Client) nzbLinkGUID(link string) string {
	absolute, err := c.resolveLink(link)
	if link == "" || err != nil {
		return ""
	}
	u, err := url.Parse(absolute)
	if err != nil || !safefetch.SameOrigin(c.Config().URL, absolute) {
		return ""
	}
	if q := u.Query(); strings.EqualFold(q.Get("t"), "get") {
		return q.Get("id")
	}
	return ""
}

// nzbNames is every name an upload goes by at this indexer: nzbIdentities, and
// the GUIDs by which the indexer would send it. Two listings of one upload may
// differ in all but one of them.
func (c *Client) nzbNames(r core.Release) []string {
	names := c.nzbIdentities(r)
	for _, guid := range []string{bareGUID(r.GUIDAttr), c.nzbLinkGUID(r.NZBURL)} {
		if guid != "" {
			names = append(names, releaseID(c.indexerID(), guid, ""))
		}
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == "" })
	slices.Sort(names)
	return slices.Compact(names)
}

// nzbUnderWay reports whether anybody but Keep downloads g's release now, on
// this server or another, or did so since Keep looked in the vault.
func (c *Client) nzbUnderWay(ctx context.Context, g *keepGrabRequest) (bool, error) {
	var others []core.Release
	c.nzbFlightMu.Lock()
	for key, f := range c.nzbFlights {
		if !strings.HasPrefix(key, keepFlightKey) {
			others = append(others, f.release)
		}
	}
	c.nzbFlightMu.Unlock()
	// In the order an NZB moves: under way, waiting to be written, stored.
	others = append(others, c.cacheWriter.pendingReleases(c.indexerID())...)
	for _, r := range others {
		if slices.ContainsFunc(c.nzbNames(r), func(name string) bool { return slices.Contains(g.ids, name) }) {
			return true, nil
		}
	}
	keys := make([]string, len(g.ids))
	for i, name := range g.ids {
		keys[i] = c.nzbNameLock(name)
	}
	if held, err := store.SessionLocked(ctx, c.db, keys); held || err != nil {
		return held, err
	}
	body, err := c.keptNZB(ctx, g.release)
	return body != nil || err != nil, nil // the next attempt gets this answer
}

// withoutReuse is hc with a new connection for every request.
func withoutReuse(hc *http.Client) *http.Client {
	base := hc.Transport
	if base == nil {
		base = egress.Transport(egress.CapIndexers)
	}
	fresh := *hc
	if t, ok := base.(*http.Transport); ok {
		t = t.Clone()
		t.DisableKeepAlives = true
		fresh.Transport = t
	}
	return &fresh
}

// askedAlready reports whether a redirect leads back to an address of via.
func askedAlready(next *http.Request, via []*http.Request) bool {
	return slices.ContainsFunc(via, func(r *http.Request) bool {
		return safefetch.SameOrigin(r.URL.String(), next.URL.String()) && r.URL.RequestURI() == next.URL.RequestURI()
	})
}

// departKeepGrab charges the download with its receipt and takes the pacer's
// turn. finish(false) takes both back. A refused download costs no turn.
func (c *Client) departKeepGrab(ctx context.Context, g *keepGrabRequest, rawURL string, timeout time.Duration) (func(bool) error, error) {
	if busy, err := c.nzbUnderWay(ctx, g); err != nil {
		return nil, err
	} else if busy {
		return nil, errNZBUnderWay
	}
	// The indexer may have been set up anew since the address was made.
	if ep, _ := ctx.Value(quotaEndpointKey{}).(quotaEndpoint); ep != c.quotaEndpoint() || !c.keepGrabSource(g.release) {
		return nil, core.ErrForegroundOnly
	}
	finish, err := c.reserveRequest(ctx, "grab", timeout)
	if err != nil {
		return nil, err
	}
	err = c.activeCooldown()
	if key := c.paceKey(rawURL); err == nil && key != "" {
		err = c.hosts.pacer(key).tryKeepDeparture(ctx)
	}
	if err != nil {
		if back := finish(false); back != nil {
			return nil, back
		}
		return nil, err
	}
	g.departed = true
	return finish, nil
}

// withKeepGrabConn reports the first connection a Keep download gets. From
// there on it counts as sent, even when writing the request fails: the
// indexer may have read it.
func withKeepGrabConn(ctx context.Context, connected func()) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected() }})
}

// chargeDBKeepGrab finishes the admission reserveDBBudget began in tx, with
// the receipt written, the account's row locked and the limits checked.
func (c *Client) chargeDBKeepGrab(ctx context.Context, tx *sql.Tx, ep quotaEndpoint, day string, g *keepGrabRequest) (func(bool) (bool, error), error) {
	if err := writeKeepGrabCharge(ctx, tx, ep.id, day, 1); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return func(sent bool) (bool, error) {
		if sent {
			return true, nil
		}
		// Nobody waits for Keep, so give a busy database time. If this
		// fails the download stays charged and its receipt open.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budgetLeaseGrace)
		defer cancel()
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		// The receipt first, as at the departure.
		if err := g.receipt.Return(ctx, tx); err != nil {
			return false, err
		}
		if err := writeKeepGrabCharge(ctx, tx, ep.id, day, -1); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}, nil
}

func writeKeepGrabCharge(ctx context.Context, tx *sql.Tx, id, day string, n int) error {
	_, err := tx.ExecContext(ctx, `UPDATE newznab_budget SET grabs=grabs+?, keep_grabs=keep_grabs+? WHERE indexer_id=? AND day=?`, n, n, id, day)
	return err
}

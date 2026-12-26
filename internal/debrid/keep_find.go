package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
)

// keepFound is what an account holds of one hash that Keep can use.
type keepFound struct {
	id    string // a finished item, else one still moving, else one that waits
	waits bool   // id waits for its file selection
}

// keepSearch looks for one hash among an account's rows, read one by one.
// A row that names another hash says nothing, whatever else of it cannot be
// read. A row that may be the wanted one and cannot be read leaves the
// search undecided unless a usable row is found.
type keepSearch struct {
	p         Provider
	hash, not string
	found     keepFound
	rank      int // of found
	undecided bool
}

func (s *keepSearch) row(id, hash string, state ObservedState) {
	switch hash = strings.ToLower(strings.TrimSpace(hash)); {
	case !reInfoHash.MatchString(hash) && !reKeepV2Hash.MatchString(hash):
		s.undecided = true
	case !strings.EqualFold(hash, s.hash):
	case !keepAddressable(s.p, id):
		s.undecided = true
	case state.Failed():
	case state == ObservedUnknown || id == s.not: // not is known to be gone, and is listed
		s.undecided = true
	default:
		rank := 1 // waits for its file selection
		switch state {
		case ObservedFinished:
			rank = 3
		case ObservedTransfer:
			rank = 2
		}
		if rank > s.rank {
			s.found, s.rank = keepFound{id, state == ObservedAwaitSelection}, rank
		}
	}
}

// result ends the search: err is what kept the listing from being read to its
// end. Only a whole listing says that the hash is not there.
func (s *keepSearch) result(err error) (keepFound, error) {
	switch {
	case s.found.id != "":
		return s.found, nil
	case err != nil:
		return keepFound{}, err
	case s.undecided:
		return keepFound{}, ErrListIncomplete
	}
	return s.found, nil
}

// keepFind reads the account's whole list for one hash: before another add
// while the answer of an earlier one is missing. Any other add asks less
// (keepLook). It walks the listing once, row by row,
// and Play's lists learn nothing from it. not is an item that turned out gone.
// An error means that the account may hold the hash: nothing is added.
func keepFind(ctx context.Context, p Provider, hash, not string) (keepFound, error) {
	s := keepSearch{p: p, hash: hash, not: not}
	switch p := p.(type) {
	case *realDebrid:
		rows, _, err := p.listPages(ctx, true, rdKeepBounds, p.keepListRows)
		for _, r := range rows {
			r = r.once()
			s.row(strings.TrimSpace(r.ID), r.Hash, classifyKeepRow(r))
		}
		if errors.Is(err, errRDListBudget) || errors.Is(err, errListUnsettled) {
			err = fmt.Errorf("%w: %w", errRDListUnknown, err) // part of the list
		}
		return s.result(err)
	case *allDebrid:
		held, err := p.readHeld(ctx, hash, p.do)
		s.found.id = held.live
		return s.result(err)
	case *torBox:
		rows, _, _, err := p.keepTorrents(ctx)
		for _, r := range rows {
			s.row(keepTBID(r.Row.ID), r.Row.Hash, r.State)
		}
		return s.result(err)
	case *offcloud:
		rows, err := p.keepHistory(ctx, apiRequest{method: http.MethodGet, strict: true})
		if rows == nil {
			return keepFound{}, err
		}
		for _, r := range rows {
			if link, skip := keepCloudHash(r.Row.OriginalLink); !skip {
				s.row(r.Row.RequestID, link, r.State)
			}
		}
		return s.result(err)
	}
	id, err := p.Find(ctx, hash)
	return keepFound{id: id}, err
}

// keepProgress looks for the hash after an earlier add of it stayed
// unconfirmed: a finished item is used and one in transfer followed, whoever
// made it. None is taken for that add's own. One waiting for its selection
// proves nothing about that add, and the add stays unconfirmed. This is the
// one case in which an add reads the whole list.
func keepProgress(ctx context.Context, p Provider, hash string) (string, error) {
	found, err := keepFind(ctx, p, hash, "")
	if err == nil && (found.id == "" || found.waits) {
		return "", errRDAddUnconfirmed
	}
	return found.id, err
}

// keepHint is an id Ether remembers for the hash, from Keep's knowledge of the
// account or from Play's lists. It may be old: its item is read before
// anything follows from it, and no id says nothing.
func (e *entry) keepHint(hash string) (id string) {
	if found, err := e.keepKnown().find(e.p, hash, ""); err == nil && found.id != "" {
		return found.id
	}
	p := e.p
	switch p := p.(type) {
	case *realDebrid:
		id, _ = p.list.known(p.opts.Now(), hash)
	case *allDebrid:
		id = p.list.known(p.opts.Now(), hash)
	case *torBox:
		id = p.findKnown(hash)
	case *offcloud:
		id = p.list.known(p.opts.Now(), hash)
	}
	return id
}

// keepForget drops a remembered item that is gone or failed from Play's lists.
func keepForget(p Provider, id string) {
	switch p := p.(type) {
	case *realDebrid:
		p.list.forget(id)
	case *allDebrid:
		p.list.forget(id)
	case *torBox:
		p.forgetKnown(id)
	case *offcloud:
		p.list.forget(id)
	}
}

// keepGone drops all that is remembered of an item that is gone.
func (s *Service) keepGone(e *entry, k *keepKnown, id string) {
	keepForget(e.p, id)
	k.gone(id, s.now())
}

// keepReclaim is reclaimOrFind for a Keep add that cannot use item stale:
// before one is added, Ether looks for another item of the hash (keepLook).
// The memory of an item that is gone or failed is dropped, and the newest page
// read before is out of date with it. One that waits for another add's file
// selection (leftover) is still there. may is asked before the account is
// read, and both before the hash is claimed.
func (s *Service) keepReclaim(ctx context.Context, e *entry, hash, stale string, leftover bool, may func() error) (string, func(), error) {
	k, not := e.keepKnown(), stale
	if leftover {
		not = ""
	} else {
		s.keepGone(e, k, stale)
	}
	found, _ := k.find(e.p, hash, not)
	if found.id == "" || found.waits {
		err := may()
		if err == nil {
			found, err = s.keepLook(ctx, e, k, hash, not)
		}
		if err != nil {
			return "", func() {}, err
		}
	}
	id, release, err := s.reclaimAdd(ctx, e, hash, stale)
	if err != nil || id != "" {
		return id, release, err
	}
	if leftover && found.waits {
		found.id = "" // stale, or another of no use either
	}
	return found.id, release, nil
}

// keepLoose, set only by tests, is told of a request of an admitted Keep add
// whose answer goes to a reader of Play's.
var keepLoose atomic.Pointer[func(context.Context, apiRequest)]

// keepReading reports a request that breaks the rule for a Keep add: every
// answer about the account, an item or its files is read by a reader of
// Keep's, which says so on its request (apiRequest.strict). The requests
// that change something, the cache checks and a file's link answer with no
// list.
func keepReading(ctx context.Context, r apiRequest, class string) {
	f := keepLoose.Load()
	if f == nil || r.strict || !keepSent(ctx) || r.path == "/queued/controlqueued" ||
		slices.Contains([]string{"add", "select", "delete", "link", "availability"}, class) {
		return
	}
	(*f)(ctx, r)
}

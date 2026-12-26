package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// KeepServer is what Keep asks of a service that has no items (keepPolicy.serves), beside who
// the account is and the link of a file. No request of it may leave anything there.
type KeepServer interface {
	// KeepCached asks in one question which of the torrents the service has cached now, no
	// more of them than its row says (keepPolicy.serves). One that the answer does not name
	// got none, which is never a no.
	KeepCached(ctx context.Context, hashes []string) (map[string]bool, error)
	// KeepFiles are all files of a torrent, core.ErrNotCached if it is not cached.
	KeepFiles(ctx context.Context, hash string) ([]File, error)
	// KeepLink is the link of one of the files that KeepFiles just gave, as it gave it. A
	// service whose files come with their links is not asked again.
	KeepLink(ctx context.Context, hash string, f File) (DirectLink, error)
}

// keepServerOf is p as Keep asks it, nil for a service with items.
func keepServerOf(p Provider) KeepServer {
	if p == nil || keepPolicyOf(p).serves == 0 {
		return nil
	}
	server, _ := p.(KeepServer)
	return server
}

// KeepServes reports whether a configured account is one without items.
func (s *Service) KeepServes(providerID string) bool {
	e := s.entryByID(providerID)
	return e != nil && keepServerOf(e.p) != nil
}

// keepServed grades a request to a service without items by how it ended.
func keepServed(ctx context.Context, err error) error {
	switch w := keepWholeOf(ctx); {
	case err == nil:
		for ; w != nil; w = w.outer {
			w.asked.Store(true)
		}
	case !exactHeld(err) && !errors.Is(err, core.ErrNotCached):
		w.fail()
	}
	return err
}

// keepCachedNow is one question for torrents, and the answers that are about them. What came
// back in part, or is longer than Ether reads, says nothing of them. That takes nothing from the
// other questions of a reading, for the same one again would get no better.
func keepCachedNow(ctx context.Context, p Provider, key string, hashes []string) (map[string]bool, error) {
	server := keepServerOf(p)
	if server == nil {
		return nil, ErrUnsupported
	}
	one := &keepWhole{}
	said, err := server.KeepCached(context.WithValue(ctx, keepWholeKey{}, one), hashes)
	if errors.Is(err, core.ErrNotCached) {
		err = fmt.Errorf("%s says that of the question and of no torrent: %w", p.Kind(), ErrTransient)
	}
	scrubProviderError(ctx, &err, key)
	if !one.complete() && (err == nil || errors.Is(err, ErrListIncomplete)) {
		said, err = nil, nil
	}
	if keepServed(ctx, err) != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, hash := range hashes {
		if is, ok := said[hash]; ok {
			out[hash] = is
		}
	}
	return out, nil
}

// keepServedFiles are the files of a cached torrent; errKeepItemGone if it is not cached.
func keepServedFiles(ctx context.Context, p Provider, hash string) ([]File, error) {
	server := keepServerOf(p)
	if server == nil {
		return nil, ErrUnsupported
	}
	files, err := server.KeepFiles(ctx, hash)
	if keepServed(ctx, err); errors.Is(err, core.ErrNotCached) {
		return nil, errKeepItemGone
	}
	if err == nil && (len(files) == 0 || !keepWholeOf(ctx).complete()) {
		err = ErrFilesIncomplete
	}
	if err != nil {
		return nil, err
	}
	files = slices.Clone(files)
	for i := range files {
		files[i].ID, files[i].selected = cmp.Or(files[i].ID, files[i].Path), true
	}
	return files, nil
}

// keepServingPolicy is the row of a kind in Options.KeepServes.
var keepServingPolicy = keepPolicy{on: true, serves: keepServesLeast, opens: true}

// keepServing is a provider of such a kind.
type keepServing struct {
	Provider
	KeepServer
	api *accountPacer
}

func (p *keepServing) apiAccount() *accountPacer { return p.api }

// KeepTracked are the torrents that Keep has, or has lost, on an account of a user.
type KeepTracked func(ctx context.Context, account string) ([]string, error)

// AskKeepAccount is the scheduled reading of an account without items. Once it is known whose
// the account is, it is asked for every torrent of tracked, and that is its list: a yes is a
// row, under the item that Keep records (core.ServedItem), and a no is an item that the list
// lacks. One that the service said nothing of is one of Unanswered.
//
// The list is whole if all were asked for and no more than a quarter of them got no answer.
// Else only a yes counts, and a no is as if nothing was said.
func (s *Service) AskKeepAccount(ctx context.Context, providerID string, tracked KeepTracked, clock func(context.Context) (time.Time, error)) Observation {
	e := s.entryByID(providerID)
	if e == nil || keepServerOf(e.p) == nil {
		return Observation{ProviderID: providerID, Err: ErrUnsupported}
	}
	return s.observeKeepAccount(context.WithValue(ctx, keepAskKey{}, tracked), e, e.config(), clock)
}

// keepAskKey holds what a reading of an account without items is for (KeepTracked). The
// matcher's is for none: it only names the account.
type keepAskKey struct{}

// ask is list for a service without items.
func (o *Observation) ask(ctx context.Context, e *entry, k *keepKnown, key string, began time.Time, now func() time.Time) error {
	o.Asked, o.SaidYes = true, map[string]time.Time{}
	var all []string
	if tracked, _ := ctx.Value(keepAskKey{}).(KeepTracked); tracked != nil {
		var err error
		if all, err = tracked(ctx, o.AccountFP); err != nil {
			return err
		}
	}
	for _, hash := range all {
		if at := k.saidYes(hash); !at.IsZero() {
			o.SaidYes[hash] = o.At.Add(at.Sub(began))
		}
	}
	said, whole := map[string]bool{}, false
	defer func() {
		o.Unanswered = slices.DeleteFunc(all, func(hash string) bool {
			is, ok := said[hash]
			return ok && (is || whole)
		})
	}()
	for some := range slices.Chunk(all, keepPolicyOf(e.p).serves) {
		answers, err := keepCachedNow(ctx, e.p, key, some)
		if errors.Is(err, core.ErrWaitingForSlot) && len(said) > 0 {
			// The minute has no more room for it. Begun again at once it would come no
			// further, and take the room of searches again.
			return ErrListIncomplete
		}
		if err != nil {
			return err
		}
		k.hear(some, answers, now())
		maps.Copy(said, answers)
		for _, hash := range some {
			if answers[hash] {
				o.Rows = append(o.Rows, ObservedItem{Kind: ObservedTorrent, ID: core.ServedItem(hash), Hash: hash, State: ObservedFinished})
			}
		}
	}
	whole = 4*(len(all)-len(said)) <= len(all)
	o.reach.ended, o.silent = true, !whole
	return nil
}

// serveInventory makes inv the matcher's view of an account without items. It has no list, so a
// torrent is there or not only by its own answer (Cached).
func (s *Service) serveInventory(e *entry, cfg config.DebridProvider, k *keepKnown, inv *KeepInventory) {
	known := func() bool { return inv.Fingerprint != "" && k.user() == inv.Fingerprint && e.knows(k) }
	read := func(ctx context.Context, fn func(context.Context) error) error {
		if !known() {
			return ErrAccountsChanged // nobody is asked before it is known who it is
		}
		return s.readForKeep(ctx, e, inv.Current, func(ctx context.Context) error {
			ctx, _ = withKeepWhole(ctx)
			return fn(ctx)
		})
	}
	ask := func(ctx context.Context, hashes []string) (said map[string]bool, err error) {
		err = read(ctx, func(ctx context.Context) (err error) {
			if said, err = keepCachedNow(ctx, e.p, cfg.APIKey, hashes); err == nil {
				k.hear(hashes, said, s.now())
			}
			return err
		})
		return said, err
	}
	inv.Past = &k.past
	inv.Cached = func(ctx context.Context, hashes []string) (map[string]bool, error) {
		if !known() {
			return nil, ErrAccountsChanged // what was said is of somebody else
		}
		said, left := k.saidLately(hashes, s.now())
		if len(left) == 0 || left[0] != hashes[0] {
			return said, nil
		}
		answers, err := ask(ctx, left[:min(len(left), keepPolicyOf(e.p).serves)])
		if err != nil {
			return nil, err
		}
		maps.Copy(said, answers)
		return said, nil
	}
	inv.State = func(ctx context.Context, hash, id string) KeepLookup {
		l := KeepLookup{Kind: ObservedTorrent, At: s.now()}
		if id != core.ServedItem(hash) {
			l.Err = errKeepLookupID
			return l
		}
		said, err := ask(ctx, []string{hash})
		switch is, ok := said[hash]; {
		case err != nil:
			l.Err = err
		case !ok:
			l.Err = ErrListIncomplete
		case is:
			l.Answer, l.Hash, l.State = KeepPresent, hash, ObservedFinished
		default:
			l.Answer = KeepGone
		}
		return l
	}
	inv.Files = func(ctx context.Context, hash, id string) (out []KeepFile, err error) {
		if id != core.ServedItem(hash) {
			return nil, errKeepLookupID
		}
		err = read(ctx, func(ctx context.Context) error {
			files, err := keepServedFiles(ctx, e.p, hash)
			k.hearFiles(hash, err, s.now())
			scrubProviderError(ctx, &err, cfg.APIKey)
			if errors.Is(err, errKeepItemGone) {
				return ErrGone
			}
			if err != nil {
				return err
			}
			if err := guardProviderFiles(cfg.APIKey, files); err != nil {
				return err
			}
			if out, err = keepRecorded(e.p, files); errors.Is(err, errKeepNoFile) {
				out, err = keepNoFile(), nil
			}
			return err
		})
		return out, err
	}
}

// openServedFile is openHeldFile for a service without items: the files of the torrent now, the
// recorded one among them, and its link.
func openServedFile(ctx context.Context, p Provider, id, hash string, pick func([]File) (int, error)) (File, DirectLink, error) {
	server := keepServerOf(p)
	if server == nil || id != core.ServedItem(hash) {
		return File{}, DirectLink{}, errHeldOtherItem
	}
	files, err := keepServedFiles(ctx, p, hash)
	if err != nil {
		return File{}, DirectLink{}, err
	}
	at, err := pick(files)
	if err != nil {
		return File{}, DirectLink{}, err
	}
	f := files[at]
	dl, err := server.KeepLink(ctx, hash, f)
	if keepServed(ctx, err); errors.Is(err, core.ErrNotCached) {
		err = errKeepLinkRefused
	}
	return f, dl, err
}

// heldItemID reports whether an item id is one that a provider's opener takes.
func heldItemID(p Provider, id string) bool {
	if keepServerOf(p) != nil || core.IsServedItem(id) {
		return keepServerOf(p) != nil && core.IsServedItem(id)
	}
	_, ad := p.(*allDebrid)
	_, tb := p.(*torBox)
	return id == strings.TrimSpace(id) && keepAddressable(p, id) && len(id) <= 256 && (!ad && !tb || reKeepNumericID.MatchString(id))
}

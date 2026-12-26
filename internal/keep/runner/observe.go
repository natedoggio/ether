package runner

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// AccountsChanged wakes the leader after a provider configuration change.
func (r Runner) AccountsChanged(ctx context.Context) {
	observes := r.Reconcile != nil && r.Reconcile.Observe != nil
	if observes {
		r.Reconcile.changed.Store(true)
		r.Reconcile.edited.Store(time.Now().UnixNano())
	}
	if r.Imports != nil {
		r.Imports.edited.Store(true)
	}
	if observes || r.Imports != nil {
		r.Store.Changed(ctx)
	}
}

// UsenetChanged wakes the leader after a change of the Usenet providers: an import that waits for
// them looks at once.
func (r Runner) UsenetChanged(ctx context.Context) {
	if r.Imports != nil {
		r.Imports.edited.Store(true)
	}
	r.Store.Changed(ctx)
}

// SearchesChanged is called with every edit of the settings. asks names what a search for a
// kept title asks and goes by: the sources, the Usenet providers, the profiles. When that is
// another than before, the titles that wait for an account with room search anew. The first
// call only says what there is.
func (r Runner) SearchesChanged(ctx context.Context, asks string) {
	if r.Reconcile == nil || r.Reconcile.Observe == nil {
		return
	}
	if before := r.Reconcile.asks.Swap(&asks); before != nil && *before != asks {
		if r.Seasons != nil {
			r.Seasons.edited.Store(true) // before they are woken
		}
		r.Reconcile.anew.Store(time.Now().UnixNano())
		r.Store.Changed(ctx)
	}
}

func (w worker) remember(ctx context.Context, o debrid.Observation) error {
	if !o.Identified() {
		return nil
	}
	if err := w.store.RememberAccount(ctx, o.ProviderID, o.CredentialFP, o.AccountFP, o.Current); err != nil {
		return err
	}
	if !o.CanShowPresence() || len(o.Rows) == 0 {
		return nil
	}
	return w.store.RecordSightings(ctx, o.ProviderID, o.AccountFP, o.At, listing(o))
}

// Observe at most one account per turn, outside any job or transaction.
// Deadlines left due are visited by the next turn.
func (w worker) observe(ctx context.Context) error {
	at, provider, fp, hold, err := w.store.NextAccountRead(ctx)
	if err != nil || at.IsZero() {
		return err
	}
	if at.UnixMilli() == 0 {
		return w.store.SeedAccountRead(ctx, hold)
	}
	now, err := w.store.DatabaseTime(ctx)
	if err != nil || at.After(now) {
		return err
	}
	a, err := w.store.StartRead(ctx, provider, fp)
	if err != nil {
		return err
	}
	o, err := w.read(ctx, provider)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	retry := observationRetry(now, o.Err)
	swapped := false
	if o.ProviderID == provider && o.Identified() {
		if err = w.store.RememberAccount(ctx, o.ProviderID, o.CredentialFP, o.AccountFP, o.Current); err != nil {
			return err
		}
		swapped = o.AccountFP != fp
		if !swapped && o.CanShowPresence() {
			l := listing(o)
			l.CanMiss, l.Answered, l.Whole = o.CanProveAbsence(), o.Answered(), o.Whole()
			stopped := false // a question did not leave: no other one will
			l.StillAnswered = o.Answered
			l.Over = func() bool { return stopped || o.Over() }
			if lookup := o.MissingLookup(); lookup != nil {
				l.CheckMissing = func(id, hash string) keep.RouteStatus {
					answer := lookup(ctx, id)
					stopped = stopped || debrid.KeepUnasked(answer.Err)
					if at := observationRetry(now, answer.Err); at.After(retry) {
						retry = at
					}
					return exactStatus(answer, hash)
				}
			}
			if facts := o.CopyFacts(); facts != nil && w.rec.RemovalStarted != nil {
				l.CopyFacts = func(id, hash string, bound []keep.BoundFile) []keep.CopyFact {
					// The torrent is bound, so no removal can begin after this
					// check: one that is not there now is not there when the
					// copy is recorded either (Store.readCopies).
					if started, err := w.rec.RemovalStarted(ctx, o.CredentialFP, id, hash); err != nil {
						stopped = true
						return keep.NotAsked
					} else if started {
						return nil
					}
					files := make([]debrid.KeepFile, len(bound))
					for i, f := range bound {
						files[i] = debrid.KeepFile{Path: f.Path, Size: f.Size}
					}
					got, err := facts(ctx, hash, id, files)
					if at := observationRetry(now, err); at.After(retry) {
						retry = at
					}
					if debrid.KeepUnasked(err) {
						stopped = true
						return keep.NotAsked
					} else if err != nil {
						return nil
					}
					out := make([]keep.CopyFact, len(got))
					for i, f := range got {
						switch f {
						case debrid.KeepCopyHas:
							out[i] = keep.CopyHas
						case debrid.KeepCopyLacks:
							out[i] = keep.CopyLacks
						}
					}
					return out
				}
			}
			if err = w.store.CompleteRead(ctx, a, l); err != nil {
				return err
			}
		}
	}
	return w.store.FinishAccountRead(ctx, a, retry, swapped)
}

// read is the scheduled reading of an account.
func (w worker) read(ctx context.Context, provider string) (debrid.Observation, error) {
	if w.rec.Serves == nil || w.rec.Ask == nil || !w.rec.Serves(provider) {
		return w.rec.Observe(ctx, provider, w.store.DatabaseTime), nil
	}
	var err error
	o := w.rec.Ask(ctx, provider, func(ctx context.Context, account string) (out []string, _ error) {
		out, err = w.store.TrackedTorrents(ctx, account)
		return out, err
	}, w.store.DatabaseTime)
	return o, err
}

func observationRetry(now time.Time, err error) time.Time {
	retry := core.SourceRetryAt(err)
	if (errors.Is(err, debrid.ErrUnsupported) || errors.Is(err, debrid.ErrAuth)) && retry.Before(now.Add(24*time.Hour)) {
		return now.Add(24 * time.Hour)
	}
	return retry
}

func exactStatus(answer debrid.KeepLookup, hash string) keep.RouteStatus {
	switch {
	case answer.Err != nil:
		return ""
	case answer.Answer == debrid.KeepGone:
		return keep.RouteGone
	case answer.Answer == debrid.KeepPresent && answer.Names(hash):
		switch answer.State {
		case debrid.ObservedFinished:
			return keep.RoutePresent
		case debrid.ObservedFailed, debrid.ObservedTooLarge:
			return keep.RouteFailed
		}
		return keep.RoutePending
	default:
		return ""
	}
}

// A queue, transfer or unknown row makes its hash uncertain, and so does a
// failed one that does not count (ShowsFailed): one that does says that this
// item is no copy. Only a finished torrent can refresh a bound copy's
// confirmation date. Rows that contradict each other (Contradicted) say only
// that their item is there.
func listing(o debrid.Observation) keep.Listing {
	l := keep.Listing{Items: make(map[string]keep.ListedCopy), Place: make(map[string]int), Uncertain: make(map[string]bool), Current: o.Current, Asked: o.Asked, SaidYes: o.SaidYes}
	for _, hash := range o.Unanswered {
		l.Uncertain[hash] = true
	}
	for i, row := range o.Rows {
		item := keep.ListedCopy{Hash: row.Hash}
		switch {
		case o.Contradicted(row):
			l.Uncertain[row.Hash] = true
		case row.Kind == debrid.ObservedTorrent && row.State == debrid.ObservedFinished:
			item.Status = keep.RoutePresent
		case o.ShowsFailed(row):
			item.Status = keep.RouteFailed
		default:
			l.Uncertain[row.Hash] = true
		}
		if row.Kind == debrid.ObservedTorrent {
			l.Items[row.ID], l.Place[row.ID] = item, i
		}
	}
	return l
}

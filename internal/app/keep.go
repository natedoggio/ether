package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/store"
)

// Build the store before debrid so even startup cleanup sees Keep's
// references. Only a full server runs the leader loop.
func (a *App) initKeep(installID string) {
	store := keep.NewStore(a.db, nil)
	if a.keepMirror != nil {
		// Before any writer can commit: no change goes unheard.
		bus, tp, _ := a.keepBus()
		a.keepMirror.Attach(store, bus, tp)
	}
	a.keepRunner = runner.Runner{Store: store, Cluster: a.cluster,
		NewPass: func(leader *keep.Store) runner.Step {
			return match.Sources{
				Title: a.catalog.Get, Search: a.resolver.SearchForKeep, Vault: a.vault,
				Inventories: a.debrid.KeepInventories, Add: a.debrid.AcquireForKeep,
				ResumeSelection: a.debrid.ResumeKeepSelection,
				Claim:           a.debrid.ReadKeepClaim, RemovalStarted: a.debrid.KeepAdoptionRemovalStarted,
				InstallID: installID, Download: func() bool { return !a.cfg.Read().Debrid.CachedOnly },
			}.LeaderPass(leader)
		},
	}
}

// A clustered node publishes the Ready record's keys inside each write.
var _ keep.TxPublisher = (*cluster.Postgres)(nil)

// keepBus is the bus the Ready record listens and publishes on: nil on a
// single server. tp sends inside a transaction on a PostgreSQL cluster,
// connected says whether its listener is up.
func (a *App) keepBus() (bus clusterbus.Bus, tp keep.TxPublisher, connected func() bool) {
	node := a.clusterNode()
	if node == nil {
		return nil, nil, nil
	}
	tp, _ = a.cluster.(keep.TxPublisher)
	if c, ok := a.cluster.(interface{ BusConnected() bool }); ok {
		connected = c.BusConnected
	}
	return node, tp, connected
}

// keptRecord returns the Ready record's loop, which listens to the cluster
// and the database and builds the record in the background; nil where no
// store was built. The store's hooks were attached when it was built.
func (a *App) keptRecord() func(context.Context) {
	m, s := a.keepMirror, a.keepRunner.Store
	if m == nil || s == nil {
		return nil
	}
	bus, _, connected := a.keepBus()
	return func(ctx context.Context) {
		if a.dbAvail != nil {
			// Notifications can be missed while the database is away.
			defer a.dbAvail.Subscribe(func(up bool) {
				if up {
					m.MarkAll()
				}
			})()
		}
		m.Run(ctx, s, bus, connected)
	}
}

// keptNotes returns the loop that writes the kept-open notes Play hands
// over on this node; nil where no store was built.
func (a *App) keptNotes() func(context.Context) {
	n, s := a.keepNotes, a.keepRunner.Store
	if n == nil || s == nil {
		return nil
	}
	return func(ctx context.Context) { n.Run(ctx, s) }
}

// startKeptReaders starts, on a specialist node that serves Play, its own
// Ready record (read-only) and the writer of the kept-open notes its Play
// hands over. Every specialist run path calls it, explicit or
// auto-managed: a record that is built but never run answers every kept
// Play with a miss. A Live TV node serves no Play.
func (a *App) startKeptReaders(ctx context.Context, background *backgroundGroup) {
	if a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		return
	}
	for _, run := range []func(context.Context){a.keptRecord(), a.keptNotes()} {
		if run != nil {
			background.start(func() { run(ctx) })
		}
	}
}

// keepStatus reports the Ready record on this node.
func (a *App) keepStatus(context.Context) any {
	if a.keepMirror == nil {
		return nil
	}
	out := map[string]any{"ready": a.keepMirror.Status()}
	if a.resolver != nil {
		out["play"] = a.resolver.KeptPlayStatus()
	}
	if a.keepNotes != nil {
		out["notes"] = a.keepNotes.Status()
	}
	return out
}

// keptService serves the Kept API on the runner's own store, so its writes
// reach the runner's change hooks. Nil where no store was built.
func (a *App) keptService() *keep.Service {
	if a.keepRunner.Store == nil || a.catalog == nil || a.resolver == nil {
		return nil
	}
	s := &keep.Service{Store: a.keepRunner.Store, Titles: a.catalog.TitleNames, ProfileFor: a.keepProfile,
		CatalogTitle: a.catalog.Get, Review: a.resolver.ReviewForKeep, Work: a.workers.Enter}
	if a.debrid != nil {
		s.Configured = a.debrid.KeepCredentials
		store := a.keepRunner.Store
		s.Holdings = func(ctx context.Context) (map[string]bool, bool) { return a.debrid.KeepHeld(ctx, store.DatabaseTime) }
	}
	return s
}

// keepProfile is the library profile user id (zero: the home profile) would
// play the catalogued title with.
func (a *App) keepProfile(ctx context.Context, id int64, key core.RatingKey) (string, error) {
	t, err := a.catalog.CachedTitle(ctx, key)
	if err != nil {
		return "", err
	}
	if t == nil || t.Key != key {
		return "", core.ErrNotFound
	}
	var user *core.User
	if id != 0 && a.users != nil {
		if user, err = a.users.User(ctx, id); errors.Is(err, core.ErrNotFound) {
			return "", nil
		} else if err != nil {
			return "", err
		}
	}
	return a.resolver.ProfileForTitle(ctx, core.ClientCaps{}, user, t).Name, nil
}

func (a *App) keepProtected(ctx context.Context, item debrid.KeepRemoval) (bool, error) {
	// A negative lookup must not scan all routes or running adoptions
	// during an online upgrade. Successful migration checks are cached.
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	for _, version := range []int{5, 8} {
		ready, err := store.Applied(ctx, a.db, "keep", version)
		if err != nil {
			return false, err
		}
		if !ready {
			return false, errors.New("keep: protection index pending")
		}
	}
	// Removal supplies one ID for either namespace. A collision keeps both.
	held, err := a.keepRunner.Store.ItemProtected(ctx, keep.ItemRef{
		ClaimID: item.ClaimID, ProviderID: item.ProviderID, CredentialFP: item.CredentialFP,
		InfoHash: item.InfoHash, ItemID: item.ItemID, QueueID: item.ItemID,
		OnAccount: item.OnAccount, Configured: item.Configured, PossibleAliases: item.PossibleAliases,
	})
	if err == nil {
		err = ctx.Err()
	}
	return held, err
}

func (a *App) keepReconcile() *runner.Reconcile {
	s := a.debrid
	return &runner.Reconcile{Credentials: s.KeepCredentials, Observe: s.ObserveKeepAccount, Removals: s.RecoverKeepRemovals, SubscribeRemovals: s.SubscribeKeepRemovals, Evidence: match.ReconcileSources{
		CanResume: func(claim debrid.KeepClaim, item string) bool {
			return !a.cfg.Read().Debrid.CachedOnly && s.CanResumeKeepSelection(claim, item)
		},
		Configured: s.KeepAccountConfigured, Observe: s.ObserveKeepAccount,
		Lookup: s.LookupKeepItem, Claim: s.ReadKeepClaim, Clock: a.keepRunner.Store.DatabaseTime,
	}.Pass}
}

// Package runner drives Keep jobs under cluster leadership.
package runner

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

type Publication func(context.Context, *keep.Store, keep.Job) error

// Step must honor cancellation. Return publication or settlement so
// the runner can commit them with the decision using the latest lease.
type Step interface {
	Run(context.Context, keep.Job) Result
}

// Liner is a step that knows which of the titles that wait for an account has its turn
// (keep.LineFunc). Without it none has one but at its own time.
type Liner interface {
	Line(ctx context.Context, rank int, had map[int64]bool) (j keep.Job, ok bool, in time.Duration, err error)
}

type Runner struct {
	Store   *keep.Store
	Cluster cluster.Cluster
	// Enabled is the owner's switch for Keep as a whole; nil is off. Off, the
	// leader only settles the adds and removals that are already open. A
	// change of it is reported to the store like any other (Store.Changed).
	Enabled func() bool
	// NewPass creates a step with the leader store and shared inventory.
	// Long passes refresh it independently of SQL page boundaries.
	NewPass func(*keep.Store) Step
	// Reconcile, when set, settles what interrupted Keep requests left at
	// the start of each leader turn (see Reconcile); its deadlines join the
	// runner's. Nil: none.
	Reconcile *Reconcile
	// Profiles are the profiles that others have taken the place of. What is kept with
	// one of them gets the other at the start of a turn, before any job. Nil: none.
	Profiles func() []keep.ProfileMove
	// Versions are the household's further versions. What is kept in one gets its profile, at
	// the start of a term and when they have changed. Nil: none.
	Versions func() []keep.Version
	// AddsOn reports whether anything new can be kept here now, from an
	// account that Keep gets copies on (debrid.KeepAvailable) or from Usenet. While it
	// does, jobs parked because adds were off are made due when a term
	// starts and when the accounts changed (AccountsChanged, which needs
	// Reconcile). Nil: never.
	AddsOn func() bool
	// Catalogue, when set, is what the leader asks where a kept episode is
	// now (keep.Follower). Nil: kept episodes are not followed.
	Catalogue *keep.Catalogue
	// Shows, when set, has the leader look at the kept shows. Nil: never.
	Shows *Shows
	// Repairs, when set, has the leader put lost copies back. Nil: never.
	Repairs *Repairs
	// Alerts, when set, has the leader tell the owner of what needs them.
	// Nil: never.
	Alerts *Alerts
	// Seasons, when set, has the leader get kept shows the episodes they miss.
	// Nil: never.
	Seasons *Seasons
	// Checks, when set, has the leader look again at kept NZBs. Nil: never.
	Checks *Checks
	// Replaced, when set, has the leader remove the copies that better ones took the place of.
	// Nil: they all stay.
	Replaced *Replaced
	// Lists makes, for each term, what has the lists keep their titles, with the
	// leader's store. Nil: they keep nothing.
	Lists func(*keep.Store) *keep.Lists
	// Imports, when set, has the leader bring in what a Sonarr or Radarr has. Nil: never.
	Imports *Imports
	// Walks makes, for each term, what goes through a list of titles that people had
	// searched for, with the leader's store. Nil: nothing does.
	Walks func(*keep.Store) *keep.Walks

	// Begin, when set, is waited for by a node that leads before its first turn, and
	// ends with ctx's error. What wakes the runner meanwhile is not lost.
	Begin func(context.Context) error

	seams *seams // tests only
}

// Topic wakes the leader's runner after a committed Keep change on any node.
// A payload is the key of a kept title to compare (Compare).
const Topic = "keep:wake"

// FeedTopic tells the leader's runner that feeds brought rows.
const FeedTopic = "keep:feeds"

const (
	pageSize = 64
	// readLifetime is how long a turn uses what it has read of the accounts: somebody
	// else can change them too.
	readLifetime = 5 * time.Minute
	// A failed turn is retried after 30 s, doubling to 30 min, seven times
	// in all; then only a wake or the last deadline read runs it again.
	retryFirst = 30 * time.Second
	retryLast  = 30 * time.Minute
	// needsRetry is how soon an idle leader asks again whether an upgrade
	// has built the columns of the stored warnings.
	needsRetry = time.Minute
	retryTries = 7
)

// seams lets tests observe the loop without the wall clock.
type seams struct {
	// arm starts the one timer the loop sleeps on: until deadline (database
	// clock) after wait, or a local retry delay when deadline is zero.
	arm func(deadline time.Time, wait time.Duration) (<-chan time.Time, func() bool)
	// armSeasons is arm for the loop of the seasons.
	armSeasons func(wait time.Duration) (<-chan time.Time, func() bool)
	// armChecks is arm for the loop that looks at kept NZBs.
	armChecks func(wait time.Duration) (<-chan time.Time, func() bool)
	// read names each store call the loop or a running job makes.
	read func(string)
	// asleep is called just before the loop blocks; pending reports a wake
	// that has already arrived, so the loop will run again at once.
	asleep func(pending func() bool)
	// now is the local clock that measures how long ago the deadlines
	// were read.
	now func() time.Time
	// ready is called once Run has subscribed to wakes and change hooks.
	ready func()
}

func (s *seams) clock() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

// off reports that Keep is switched off (Enabled).
func (r Runner) off() bool { return r.Enabled == nil || !r.Enabled() }

func (r Runner) arm(deadline time.Time, wait time.Duration) (<-chan time.Time, func() bool) {
	if r.seams != nil && r.seams.arm != nil {
		return r.seams.arm(deadline, wait)
	}
	t := time.NewTimer(wait)
	return t.C, t.Stop
}

func (s *seams) note(name string) {
	if s != nil && s.read != nil {
		s.read(name)
	}
}

// Run keeps the Keep runner on this node: it reports this node's committed
// changes to the leader, and while this node leads it runs due work and
// then sleeps until the earliest stored deadline, a wake or cancellation.
// With nothing due it arms no timer and makes no query.
func (r Runner) Run(ctx context.Context) {
	wake := newSignal()
	asked := &looks{}
	poke := func(title []byte) {
		if key, err := core.ParseRatingKey(string(title)); err == nil {
			asked.add(key)
		}
		wake.poke()
	}
	var removalGen atomic.Uint64
	pokeRemoval := func() {
		removalGen.Add(1)
		wake.poke()
	}
	// Subscribe before the first read: a change committed meanwhile still
	// wakes the loop. A resync means this node's listener reconnected and
	// may have missed notifications.
	defer r.Cluster.Subscribe(Topic, poke)()
	defer r.Cluster.Subscribe(cluster.TopicResync, func([]byte) { pokeRemoval() })()
	shows := &showState{}
	if r.Shows != nil {
		// A server that joined may be of an older version, and one that left
		// may have left something behind (Shows.Known).
		defer r.Cluster.Subscribe(cluster.TopicMembers, func([]byte) {
			shows.members.Store(true)
			wake.poke()
		})()
	}
	if r.Seasons != nil {
		defer r.Cluster.Subscribe(FeedTopic, func([]byte) { r.Seasons.news().poke() })()
	}
	if r.Reconcile != nil && r.Reconcile.Removals != nil {
		defer r.Cluster.Subscribe(debrid.TopicKeepRemoval, func([]byte) { pokeRemoval() })()
		if subscribe := r.Reconcile.SubscribeRemovals; subscribe != nil {
			defer subscribe(pokeRemoval)()
		}
	}
	defer r.WakeLeader()()
	if _, ok := r.Cluster.(cluster.TxPublisher); ok {
		// WakeLeader reaches the others; this node is poked after the commit.
		defer r.Store.OnChange(func(context.Context) { wake.poke() })()
	}
	if r.seams != nil && r.seams.ready != nil {
		r.seams.ready()
	}
	r.Cluster.RunAsLeader(ctx, "keep", func(ctx context.Context) {
		if r.Begin == nil || r.Begin(ctx) == nil {
			r.lead(ctx, wake, asked, removalGen.Load, shows)
		}
	})
}

// WakeLeader has the leader's runner hear of what this node's store changes,
// until stop. Run does it for its own node; a server that writes and does not
// run it needs it too.
func (r Runner) WakeLeader() (stop func()) {
	if tp, ok := r.Cluster.(cluster.TxPublisher); ok {
		// Other nodes hear of a change through its own transaction: the
		// notification commits with the change, and one that cannot be
		// queued fails the write.
		return r.Store.OnChangeTx(func(ctx context.Context, tx *sql.Tx) error {
			return tp.PublishTx(ctx, tx, Topic, nil)
		})
	}
	// A single node's bus is in-process: publication cannot be lost.
	return r.Store.OnChange(r.publish)
}

// publish tells this node's runner about a change on a single node.
func (r Runner) publish(ctx context.Context) {
	if err := r.Cluster.Publish(context.WithoutCancel(ctx), Topic, nil); err != nil {
		slog.Debug("keep runner wake not sent", "error", err)
	}
}

// errLeft is a turn that completed but left work it met: a due job the walk
// visited and that its claim refused, or a lease that had expired when the
// recovery ran and is still there.
var errLeft = errors.New("keep runner: a due job or an expired lease was left")

// verdict is how a turn ended.
type verdict struct {
	d     keep.Deadlines
	read  bool  // the deadlines were read
	again bool  // run another turn at once
	left  bool  // the turn completed and left work it met (err is errLeft)
	err   error // a store or recovery error, or errLeft
}

// lead runs this node's term. Each turn recovers expired leases, runs
// everything due from the start of the due index, then reads the deadlines
// afresh and sleeps until the earliest one ahead or a wake.
//
// A failed turn is retried retryTries times, never past the earliest
// deadline last read. The retries are counted apart for the two ways a turn
// fails. A turn that completed (recovery, walk and deadline read) but left
// work it met uses up row retries: it ran everything it could, and work
// written while it ran comes with a wake. A turn on which the store or a
// recovery failed uses up store retries. A store failure never uses up or
// ends the row count; any completed turn, also one that leaves work, ends
// the store count. Every wake advances the signal's generation, and a turn
// that starts after the generation moved, whatever started it, starts both
// counts afresh. So the loop sleeps with no timer while work is due only
// once the scheduled row retries or store retries are used up.
func (r Runner) lead(ctx context.Context, wake *signal, asked *looks, removalGeneration func() uint64, shows *showState) {
	shows.members.Store(true) // another leader's term may have left something
	w := worker{store: r.Store, node: r.Cluster.Self().ID, wake: wake, seams: r.seams, rec: r.Reconcile, rs: &reconState{}, needs: &needsCheck{}, vain: &Vain{}, addsOn: r.AddsOn, owed: &owedWake{}, tries: new(int), catalogue: r.Catalogue, looks: asked, shows: r.Shows, showState: shows, repairs: r.Repairs, repairState: &repairState{}, alerts: r.Alerts, alertState: &alertState{},
		off: r.off, profiles: r.Profiles, versions: r.Versions, replaced: r.Replaced}
	if r.Cluster.Mode() == cluster.ModePostgres {
		w.epoch = r.Cluster.Epoch()
		if w.epoch == 0 {
			return
		}
	}
	// Recoveries commit only under this term's epoch, like job progress.
	w.store = r.Store.AsLeader(w.node, w.epoch)
	w.store.ForgetReplaced() // another leader can have done anything with them
	w.ended = newSignal()
	if r.Walks != nil {
		w.walks = r.Walks(w.store)
		w.walks.Changed, w.walks.Told = w.changed(), w.ended.poke
	}
	defer r.leadSeasons(ctx, w.store, wake, w.ended, w.walks)()
	defer r.leadChecks(ctx, w.store, wake)()
	defer r.leadImports(ctx, w, wake)()
	if r.Lists != nil {
		w.lists = r.Lists(w.store)
	}
	// known is the earliest deadline ahead at the last successful read
	// (database clock), how far ahead it was, and the local time of that
	// read. It is forgotten once reached, or when a read finds no deadline
	// ahead and nothing that fell due during the turn.
	var known struct {
		at   time.Time
		left time.Duration
		read time.Time
	}
	started, rows, stored := false, 0, 0
	_, seen := wake.take()
	seenRemovals := removalGeneration()
	for ctx.Err() == nil {
		// The one place a turn starts, whether a wake, a timer or a repeat
		// led here: a wake since the last turn started ends both counts.
		woken, gen := wake.take()
		if gen != seen {
			rows, stored, seen = 0, 0, gen
		}
		if gen := removalGeneration(); gen != seenRemovals {
			w.rs.after, w.rs.walking = "", time.Time{}
			seenRemovals = gen
		}
		v := w.turn(ctx, &started, func() Step { return r.NewPass(w.store) })
		d, err := v.d, v.err
		failed := err != nil && !v.left // the store or a recovery failed
		if !failed {
			stored = 0
		}
		if err == nil {
			rows = 0
		}
		// A remembered deadline that passed while a turn the store failed
		// ran is run at once, by the database's reading or the local one:
		// that turn may not have reached it. Checked before the read may
		// replace or forget it.
		passed := failed && !known.at.IsZero() &&
			(known.left <= r.seams.clock().Sub(known.read) || v.read && !known.at.After(d.Now))
		if passed {
			known.at = time.Time{}
		}
		switch {
		case v.read && !d.Next.IsZero():
			known.at, known.left, known.read = d.Next, d.Next.Sub(d.Now), r.seams.clock()
		case v.read && (!d.Fell || !known.at.After(d.Now)):
			known.at = time.Time{}
		}
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, keep.ErrNotLeader):
			// Another node has led since this term began: end it.
			report(ctx, err)
			return
		case v.again || passed:
			// Work fell due during the turn, there is still work the walk
			// did not meet, or a remembered deadline passed: run it now. A
			// failure in this turn is reported and uses up no retry.
			report(ctx, err)
			continue
		}
		// Measured now, so a slow turn never sleeps past the deadline.
		var left time.Duration
		if !known.at.IsZero() {
			left = max(known.left-r.seams.clock().Sub(known.read), 0)
		}
		wait, armed, deadline := time.Duration(0), false, false
		if err != nil {
			report(ctx, err)
			tries := &rows
			if failed {
				tries = &stored
			}
			if *tries < retryTries {
				wait, armed = min(retryFirst<<*tries, retryLast), true
				*tries++
			}
		}
		if !known.at.IsZero() && (!armed || left <= wait) {
			wait, armed, deadline = left, true, true
		}
		var fired <-chan time.Time
		stop := func() bool { return false }
		if armed {
			at := time.Time{}
			if deadline {
				at = known.at
			}
			fired, stop = r.arm(at, wait)
		}
		if r.seams != nil && r.seams.asleep != nil {
			r.seams.asleep(func() bool {
				select {
				case <-woken:
					return true
				default:
					return false
				}
			})
		}
		select {
		case <-ctx.Done():
		case <-woken:
		case <-fired:
			if deadline {
				known.at = time.Time{}
			}
		}
		stop()
	}
}

// turn is one pass of the loop. It reports the deadlines it read after the
// pass, whether it read them, and whether to run again at once. The turn
// fails on a store or recovery error, or when it completed and left work it
// met (errLeft); work that fell due after the walk's or the recovery's time
// is not a failure, and is run at once.
func (w worker) turn(ctx context.Context, started *bool, newPass func() Step) verdict {
	changed := 0
	var recovered time.Time
	var wakes <-chan struct{} // what comes from here on goes before the shows
	if w.wake != nil {
		wakes = w.wake.next()
	}
	observing := w.rec != nil && w.rec.Observe != nil
	if !*started {
		// RunAsLeader has joined the last term, including its step.
		// Release this node's old leases and expired ones, and give work
		// parked by a permanent error one new attempt.
		w.seams.note("requeue")
		n, at, err := w.store.RequeueAt(ctx, w.node)
		if err != nil {
			return verdict{err: err}
		}
		w.seams.note("requeue-parked")
		m, err := w.store.RequeueParked(ctx)
		if err != nil {
			return verdict{err: err}
		}
		w.wakeLater()
		*started, changed, recovered = true, n+m, at
		if observing {
			w.rec.changed.Store(true) // owed until it succeeds, whatever fails first
			for _, edit := range []*atomic.Int64{&w.rec.edited, &w.rec.anew} {
				if seen := edit.Load(); seen != 0 && time.Since(time.Unix(0, seen)) > editedFor {
					edit.Store(0) // the server that led has seen to it
				}
			}
		}
	} else {
		// A lease ran out: its worker stopped renewing it.
		w.seams.note("requeue-expired")
		n, at, err := w.store.RequeueExpiredAt(ctx)
		if err != nil {
			return verdict{err: err}
		}
		changed, recovered = n, at
	}
	if w.profiles != nil {
		if err := w.store.MoveProfiles(ctx, w.profiles()); err != nil {
			return verdict{err: err}
		}
	}
	if w.versions != nil {
		if err := w.store.FollowVersions(ctx, w.versions(), w.off != nil && w.off()); err != nil {
			return verdict{err: err}
		}
	}
	if w.off != nil && w.off() {
		return w.settleOpen(ctx, recovered)
	}
	if err := w.checkNeeds(ctx); err != nil {
		return verdict{err: err}
	}
	if observing && w.rec.changed.Swap(false) {
		var configured map[string]string
		if w.rec.Credentials != nil {
			configured = w.rec.Credentials()
		}
		if err := w.store.PrepareAccountReads(ctx, configured); err != nil {
			w.rec.changed.Store(true)
			return verdict{err: err}
		}
		w.wakeLater()
	}
	if observing && w.rec.edited.Swap(0) != 0 {
		n, err := w.store.AccountsEdited(ctx)
		if err != nil {
			w.rec.edited.Store(time.Now().UnixNano())
			return verdict{err: err}
		}
		w.vain.Clear()
		if changed += n; w.ended != nil {
			w.ended.poke() // the seasons were asked too
		}
	}
	if observing && w.rec.anew.Swap(0) != 0 {
		n, err := w.store.SearchesEdited(ctx)
		if err != nil {
			w.rec.anew.Store(time.Now().UnixNano())
			return verdict{err: err}
		}
		w.vain.Clear()
		changed += n
	}
	if w.tries != nil {
		n, went, err := w.store.FollowTries(ctx, *w.tries)
		if err != nil {
			return verdict{err: err}
		}
		*w.tries = n
		changed += went
	}
	// A failed wake stays owed with its own retry (wakeAddsOff). A lost
	// leadership or an ended context ends the turn here as at every step.
	woken, wakeErr := w.wakeAddsOff(ctx)
	if errors.Is(wakeErr, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: errors.Join(wakeErr, ctx.Err())}
	}
	report(ctx, wakeErr)
	changed += woken
	flags, evidenceErr := w.store.FlagAccountWaits(ctx, recovered)
	if errors.Is(evidenceErr, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: evidenceErr}
	}
	if flags == pageSize && evidenceErr == nil {
		return verdict{again: true}
	}
	observeCtx := ctx
	if observing {
		ctx = debrid.WithKeepReadings(ctx, w.store.DatabaseTime, w.remember)
	}
	// First what persons block now, so that nothing goes on for the sake of a block that
	// was lifted.
	compared, compareErr := w.compareTurn(observeCtx, recovered, wakes)
	if errors.Is(compareErr, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: errors.Join(compareErr, ctx.Err())}
	}
	changed += compared
	// Reconciliation runs before the walk, which then meets a job it made
	// due (an adoption, a closed add) in the same turn. Its store errors
	// fail the turn, after the walk.
	var reconErr error
	more := false
	if w.rec != nil {
		r, err := w.reconcile(ctx)
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			return verdict{err: err}
		}
		changed, more, reconErr = changed+r.progress, r.more, err
	}
	w.seams.note("walk")
	w.line = &keep.LineLeft{}
	walked, handled, failed, err := w.pass(ctx, time.Now, newPass)
	if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: err}
	}
	if errors.Is(err, errOff) {
		return verdict{again: true}
	}
	if observing {
		reconErr = errors.Join(reconErr, w.observe(observeCtx))
	}
	var departed int
	var departErr error
	if w.lists != nil {
		departed, _, departErr = w.listsTurn(observeCtx, wakes, w.lists.Depart)
		if errors.Is(departErr, keep.ErrNotLeader) || ctx.Err() != nil {
			return verdict{err: errors.Join(departErr, ctx.Err())}
		}
	}
	repaired, repairErr := w.repairTurn(observeCtx, recovered, wakes)
	if errors.Is(repairErr, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: repairErr}
	}
	reconErr = errors.Join(reconErr, compareErr, repairErr)
	looked, showErr := w.showsTurn(observeCtx, recovered, wakes)
	if errors.Is(showErr, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: showErr}
	}
	var listed int
	var listsWait time.Duration
	var listErr error
	if w.lists != nil {
		listed, listsWait, listErr = w.listsTurn(observeCtx, wakes, w.lists.Next)
		if errors.Is(listErr, keep.ErrNotLeader) || ctx.Err() != nil {
			return verdict{err: errors.Join(listErr, ctx.Err())}
		}
	}
	reconErr = errors.Join(reconErr, departErr, showErr, listErr)
	w.prune(ctx, recovered)
	w.checkStories(ctx, recovered)
	nextAlert, alertErr := w.alertTurn(ctx)
	if errors.Is(alertErr, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: errors.Join(alertErr, ctx.Err())}
	}
	// Last, for it asks a service: what this turn replaced goes in the same one.
	replaced, nextReplaced, replacedErr := w.replaced.Turn(observeCtx, w.store, w.off)
	if errors.Is(replacedErr, keep.ErrNotLeader) || ctx.Err() != nil {
		return verdict{err: errors.Join(replacedErr, ctx.Err())}
	}
	if replaced {
		changed++
	}
	changed += handled + flags + departed + looked + listed + repaired
	if changed > 0 && w.ended != nil {
		w.ended.poke()
	}
	reconErr = errors.Join(reconErr, evidenceErr, alertErr, replacedErr)
	left := err == nil && reconErr == nil && failed > 0
	err = errors.Join(err, reconErr)
	if left {
		err = errLeft
	}
	// Read even after a failed pass: the retries then know the deadlines.
	w.seams.note("deadlines")
	d, readErr := w.store.NextDeadlines(ctx, walked, recovered)
	// Reconciliation's deadlines: the removal walk's next page or its
	// earliest record, and the earliest open add a pass may settle. Ahead
	// of d.Now they are wake times; at or before it they are due work.
	// Every row a pass settles or defers reads again after the pass, and
	// a row it skips belongs to a running job, which the read leaves out.
	// A failed read of the open adds' deadline fails the turn like a store
	// error and keeps the deadlines read: the runner still wakes for them.
	dueRecon := false
	if readErr == nil && due(&d, d.Flag) && evidenceErr == nil {
		if flags > 0 || d.Flag.After(recovered) {
			d.Fell = true
		} else if err == nil {
			left, err = true, errLeft
		}
	}
	if w.rec != nil && readErr == nil {
		dueRecon = due(&d, w.rs.next) || more || dueRecon
		if w.rec.Evidence != nil {
			w.seams.note("dispatch-deadline")
			if at, err2 := w.store.EarliestDispatchRead(ctx); err2 != nil {
				if left {
					err = nil // errLeft: the store failure decides
				}
				left, err = false, errors.Join(err, err2)
			} else {
				dueRecon = due(&d, at) || dueRecon
			}
		}
	}
	if wakeErr != nil {
		// The owed wake failed: the runner wakes to try it again.
		due(&d, d.Now.Add(w.owed.retryAfter()))
	}
	if observing && readErr == nil {
		var at time.Time
		at, _, _, _, readErr = w.store.NextAccountRead(ctx)
		dueRecon = due(&d, at) || dueRecon
	}
	if readErr == nil && w.rs != nil && w.catalogue != nil {
		dueRecon = due(&d, w.rs.storyAt) || dueRecon
	}
	if readErr == nil {
		var at time.Time
		at, readErr = w.nextShow(ctx, d.Now)
		dueRecon = due(&d, at) || dueRecon
		dueRecon = due(&d, nextAlert) || dueRecon
		dueRecon = due(&d, nextReplaced) || dueRecon
		if listsWait > 0 {
			due(&d, d.Now.Add(listsWait))
		}
		if w.walks != nil {
			goesOn, at := w.walks.More()
			dueRecon = due(&d, at) || goesOn || dueRecon
		}
	}
	if readErr == nil {
		var at time.Time
		at, readErr = w.nextRepair(ctx, d.Now)
		dueRecon = due(&d, at) || dueRecon
	}
	if readErr == nil && w.line.In > 0 {
		due(&d, d.Now.Add(w.line.In))
	}
	dueRecon = dueRecon || w.line.Again
	if readErr == nil && w.needs != nil && w.needs.pending {
		due(&d, d.Now.Add(needsRetry))
	}
	switch {
	case readErr != nil:
		return verdict{err: errors.Join(err, readErr)}
	case d.Fell:
		// A deadline the walk or the recovery could not yet see is due.
		return verdict{d: d, read: true, again: true, left: left, err: err}
	case err != nil && !left:
		return verdict{d: d, read: true, err: err}
	case (d.Due || d.Expired || dueRecon) && changed > 0:
		// A turn that made progress and still finds work runs again: work
		// that ran may stand in front of work added meanwhile.
		return verdict{d: d, read: true, again: true, left: left, err: err}
	case err != nil:
		return verdict{d: d, read: true, left: true, err: err}
	case d.Survived:
		// A lease that had expired when the recovery ran is still there.
		return verdict{d: d, read: true, left: true, err: errLeft}
	case d.Due || d.Expired || dueRecon:
		// Due work the walk did not meet: added after it read the highest
		// id, or moved behind its cursor while it ran. Each needs a write,
		// and so a wake, that the next walk sees; an expired lease here has
		// Fell or Survived. Reconciliation's work here fell due after its
		// pass read it, or is the removal walk's next page.
		return verdict{d: d, read: true, again: true}
	}
	return verdict{d: d, read: true}
}

// errOff ends a walk in which Keep was switched off. The job that ran then was
// finished; the others stay due.
var errOff = errors.New("keep runner: switched off")

// settleOpen is the rest of a turn while Keep is off, after the recovery of
// leases: it settles the open adds and the removals, and starts no job, search
// or scheduled reading. An add whose item is known to be on the account waits
// for its job, and is not read again until Keep is on. With nothing else open
// there is no deadline, so the leader sleeps until a wake; switching Keep on is
// one.
func (w worker) settleOpen(ctx context.Context, recovered time.Time) verdict {
	w.noJobs = true
	var r reconciled
	var err error
	if w.rec != nil {
		pass := ctx
		if w.rec.Observe != nil {
			pass = debrid.WithKeepReadings(ctx, w.store.DatabaseTime, w.remember)
		}
		r, err = w.reconcile(pass)
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			return verdict{err: err}
		}
	}
	w.seams.note("lease-deadlines")
	d, readErr := w.store.LeaseDeadlines(ctx, recovered)
	if readErr != nil {
		return verdict{err: errors.Join(err, readErr)}
	}
	again := d.Fell || r.more
	if w.rec != nil {
		again = due(&d, w.rs.next) || again
		if w.rec.Evidence != nil {
			w.seams.note("dispatch-deadline")
			at, readErr := w.store.EarliestUnansweredRead(ctx)
			err = errors.Join(err, readErr)
			again = due(&d, at) || again
		}
	}
	switch {
	case err != nil:
		return verdict{d: d, read: true, err: err}
	case d.Survived:
		return verdict{d: d, read: true, left: true, err: errLeft}
	}
	return verdict{d: d, read: true, again: again}
}

// checkNeeds corrects the stored warnings once a term, after a server of an
// earlier version may have led or written. A later turn goes on where a
// failure or an unfinished upgrade stopped it; the upgrade wakes nobody, so
// the turn then sets a deadline of its own (needsRetry).
func (w worker) checkNeeds(ctx context.Context) error {
	for w.needs != nil && !w.needs.done {
		next, done, err := w.store.CheckNeeds(ctx, w.needs.cursor)
		if errors.Is(err, keep.ErrPending) {
			w.needs.pending = true
			return nil
		}
		if err != nil {
			return err
		}
		*w.needs = needsCheck{cursor: next, done: done}
	}
	return nil
}

// prune walks the history once a day, on turns that run anyway and after
// their work: pruneSteps short transactions a turn, and the next turn goes
// on. A term's first walk waits an hour, so a start has nothing extra to do.
// A failure is reported and tried again on a later turn: the history is
// never a reason to run or to fail one.
func (w worker) prune(ctx context.Context, now time.Time) {
	if w.rs == nil {
		return
	}
	if w.rs.pruneAt.IsZero() {
		w.rs.pruneAfter, w.rs.pruneAt = -1, now.Add(pruneFirst)
	}
	if w.rs.pruneExcluded {
		w.pruneExcluded(ctx)
	}
	if now.Before(w.rs.pruneAt) {
		return
	}
	for range pruneSteps {
		w.seams.note("history")
		next, more, err := w.store.PruneHistory(ctx, w.rs.pruneAfter)
		if err != nil {
			report(ctx, err)
			return
		}
		if w.rs.pruneAfter = next; !more {
			w.rs.pruneAfter, w.rs.pruneAt = -1, now.Add(keep.HistoryPruneEvery)
			w.rs.pruneExcluded = true
			return
		}
	}
}

// pruneExcluded follows the walk over the history, from the next turn on until
// nothing is left.
func (w worker) pruneExcluded(ctx context.Context) {
	for range pruneSteps {
		w.seams.note("exclusions")
		more, err := w.store.PruneExclusions(ctx)
		if err != nil {
			report(ctx, err)
			return
		}
		if w.rs.pruneExcluded = more; !more {
			return
		}
	}
}

const (
	pruneSteps = 20
	pruneFirst = time.Hour
)

const (
	storySteps = 10 // of keep.StoryPage bindings each
	storyFirst = 10 * time.Minute
	storyEvery = 24 * time.Hour
)

// again is when to look again at what is not settled after wait, the
// tries-th time in a row: never sooner than a minute, then ever later up to
// an hour.
func again(now time.Time, wait time.Duration, tries int) time.Time {
	return now.Add(max(wait+time.Second, min(keep.RetrySoon<<min(tries, 6), keep.SecondLook)))
}

// Compare has the leader, on whatever node, compare the show of a kept title
// with the catalogue at once: a request found another episode at its key. The
// daily walk does it if the wake is lost.
func Compare(ctx context.Context, c cluster.Cluster, key core.RatingKey) {
	if err := c.Publish(ctx, Topic, []byte(key.String())); err != nil {
		slog.Debug("keep runner wake not sent", "error", err)
	}
}

// maxLooks bounds the keys a node remembers; past it everything is compared.
const maxLooks = 256

// looks are the kept titles whose shows are to be compared at once.
type looks struct {
	mu   sync.Mutex
	keys []core.RatingKey
}

func (l *looks) add(key core.RatingKey) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.keys) <= maxLooks && !slices.Contains(l.keys, key) {
		l.keys = append(l.keys, key)
	}
}

func (l *looks) take() (keys []core.RatingKey, all bool) {
	if l == nil {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	keys, l.keys = l.keys, nil
	return keys, len(keys) > maxLooks
}

// checkStories compares what is kept with the catalogue once a day, soon
// after a term began and when a row wants a second look, and single shows
// when a request or a job found another episode at a title's key.
func (w worker) checkStories(ctx context.Context, now time.Time) {
	if w.rs == nil || w.catalogue == nil {
		return
	}
	if w.rs.storyAt.IsZero() {
		w.rs.storyAt = now.Add(storyFirst)
	}
	if keys, all := w.looks.take(); all {
		w.rs.storyAt = now
	} else if len(keys) > 0 {
		w.seams.note("look")
		wait, err := w.follower(ctx).Look(ctx, keys)
		if report(ctx, err); err != nil || wait > 0 {
			w.rs.storyAt = earliest(w.rs.storyAt, again(now, wait, w.rs.storyTries))
			w.rs.storyTries++
		}
	}
	if now.Before(w.rs.storyAt) {
		return
	}
	for range storySteps {
		w.seams.note("stories")
		f := w.follower(ctx)
		f.Daily = !now.Before(w.rs.storyDay)
		next, more, wait, err := f.Check(ctx, w.rs.storyAfter)
		report(ctx, err)
		if wait > 0 && (w.rs.storyWait == 0 || wait < w.rs.storyWait) {
			w.rs.storyWait = wait
		}
		if err != nil && next == w.rs.storyAfter {
			w.rs.storyAt = again(now, 0, w.rs.storyTries)
			w.rs.storyTries++
			return
		}
		if w.rs.storyAfter = next; more {
			continue
		}
		if f.Daily {
			w.rs.storyDay = now.Add(storyEvery)
		}
		if w.rs.storyAfter, w.rs.storyAt = 0, now.Add(storyEvery); w.rs.storyWait == 0 {
			w.rs.storyTries = 0
			return
		}
		w.rs.storyAt = again(now, w.rs.storyWait, w.rs.storyTries)
		w.rs.storyWait, w.rs.storyTries = 0, w.rs.storyTries+1
		return
	}
	w.rs.storyAt = now // the rest in the next turn, which follows at once
}

func (w worker) follower(ctx context.Context) keep.Follower {
	return keep.Follower{Store: w.store, Catalogue: *w.catalogue, Moved: func() { w.repairs.compareAgain(ctx, w.store) }}
}

func report(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil && (!errors.Is(err, keep.ErrStale) || errors.Is(err, keep.ErrNotLeader)) {
		slog.Warn("keep runner", "error", err)
	}
}

type worker struct {
	replaced *Replaced
	store    *keep.Store
	node     string
	epoch    int64
	wake     *signal
	seams    *seams
	rec      *Reconcile  // nil: no reconciliation
	rs       *reconState // the term's, with rec
	off      func() bool // Keep is switched off; nil: never

	profiles func() []keep.ProfileMove
	versions func() []keep.Version
	// noJobs is set for a turn that starts no job: it leaves alone the open
	// adds that only their job can finish.
	noJobs bool
	needs  *needsCheck // the term's; nil: no check
	// addsOn is Runner.AddsOn; owed, the term's, is the wake of adds-off
	// jobs it owes (wakeAddsOff).
	addsOn func() bool
	owed   *owedWake
	tries  *int // the number that this term went by last (keep.FollowTries)

	catalogue *keep.Catalogue // nil: kept episodes are not followed
	looks     *looks          // nil: none are asked for

	// shows is Runner.Shows; showState the term's, with it.
	shows     *Shows
	showState *showState

	// repairs is Runner.Repairs; repairState the term's, with it.
	repairs     *Repairs
	repairState *repairState

	// alerts is Runner.Alerts; alertState the term's, with it.
	alerts     *Alerts
	alertState *alertState

	ended *signal     // told when a turn did something; nil: nobody listens
	lists *keep.Lists // the term's; nil: none
	walks *keep.Walks // the term's; nil: none

	vain *Vain          // the term's; nil: nobody counts
	line *keep.LineLeft // what the last walk left of the line; nil: nobody is served in it
}

// editedFor is how long a server that begins to lead still sees to an edit of the accounts or
// the searches that
// it saw before: the one that led may have ended first.
const editedFor = 10 * time.Minute

// needsCheck is how far a term's one check of the stored warnings
// (keep.CheckNeeds) has come.
type needsCheck struct {
	cursor  string
	done    bool
	pending bool // an upgrade has not built the columns yet
}

// owedWake is a wake of adds-off jobs a term owes: pending until one
// succeeds while adds are on, and how many in a row failed.
type owedWake struct {
	pending bool
	failed  int
}

// wakeLater owes a wake of the jobs parked because Keep adds were off:
// when a term starts and when the provider accounts changed, the moments
// adds can have come on.
func (w worker) wakeLater() {
	if w.owed != nil {
		w.owed.pending = true
	}
}

// wakeAddsOff runs an owed wake. A wake stays owed until one succeeds
// while an account here takes Keep adds: one skipped because none does
// waits for one that does. The wake only saves the parked jobs the rest of
// their wait, so a failed statement never decides a turn: it is reported, stays
// owed and is tried on the next turn, which a deadline of its own brings
// after the runner's retry spacing (retryAfter); the turn and its verdict
// go on as if it had not run.
func (w worker) wakeAddsOff(ctx context.Context) (int, error) {
	o := w.owed
	if o == nil || !o.pending || w.addsOn == nil || !w.addsOn() {
		return 0, nil
	}
	w.seams.note("wake-adds-off")
	n, err := w.store.WakeAddsOff(ctx)
	if err != nil {
		o.failed++
		return 0, err
	}
	*o = owedWake{}
	return n, nil
}

// retryAfter is how long after its failed attempts an owed wake is tried
// again: the spacing of the runner's own retries, growing to its longest.
func (o *owedWake) retryAfter() time.Duration {
	return min(retryFirst<<min(max(o.failed-1, 0), retryTries), retryLast)
}

// pass visits the jobs due at the database time it returns, from the start
// of the due index, and returns how many it handled (claimed, or taken out
// of the index) and how many its claim refused and it could not take out.
// Those stay due. A job that had already left the index (Unblock's Gone) is
// neither. A claim or a repair the store fails on does not stop the
// walk; its error is returned with the walk's own.
func (w worker) pass(ctx context.Context, now func() time.Time, newPass func() Step) (time.Time, int, int, error) {
	var step Step
	var refresh time.Time
	var storeErr error
	handled, failed := 0, 0
	joined := map[int64]int64{} // those that had a turn in the round of another version, by the revision before it
	// This monotonic clock measures local cache age only. All job and
	// lease deadlines use database time.
	fresh := func() Step {
		if at := now(); step == nil || !at.Before(refresh) {
			step = newPass()
			refresh = at.Add(readLifetime)
		}
		return step
	}
	// begun is the round that the step of j made, and of the one that j has its turn in, if any.
	visit := func(j keep.Job, a action, list bool, of *Round) (begun *Round, claimed bool, err error) {
		if w.off != nil && w.off() {
			return nil, false, errOff
		}
		// Watch for invalidation from before the claim, so a change that
		// lands between the claim and the step is still seen.
		var invalid <-chan struct{}
		if w.wake != nil {
			invalid = w.wake.next()
		}
		w.seams.note("claim")
		leased, err := w.advance(ctx, j, a, Result{})
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			return nil, false, errors.Join(err, ctx.Err())
		}
		if of != nil && (errors.Is(err, keep.ErrStale) || errors.Is(err, keep.ErrInvalidJob)) {
			return nil, false, nil // it is out of the round
		}
		if err != nil {
			// The claim refused the job or failed: take it out of what is
			// due unless it changed since the page was read.
			refused := errors.Is(err, keep.ErrStale) || errors.Is(err, keep.ErrInvalidJob)
			if errors.Is(err, keep.ErrInvalidJob) {
				slog.Warn("keep runner: closing a job that cannot be claimed", "job", j.ID, "error", err)
			} else if !refused {
				storeErr = errors.Join(storeErr, err)
			}
			w.seams.note("unblock")
			found, err := w.store.Unblock(ctx, j.ID, j.Revision)
			if errors.Is(err, keep.ErrNotLeader) {
				return nil, false, err
			}
			// A job that left the due index since the page was read
			// (Unkeep, supersession) is neither: its writer woke us.
			switch {
			case err != nil:
				storeErr = errors.Join(storeErr, err)
			case found == keep.Moved:
				handled++
			case found == keep.StillDue && refused:
				failed++
			}
			return nil, false, nil
		}
		handled++
		if leased.Status != keep.JobRunning {
			return nil, leased.Status != keep.JobParked, nil // one that was put off had no turn
		}
		heartbeat := time.NewTicker(renewEvery)
		defer heartbeat.Stop()
		noting := notingStep{Step: fresh(), store: w.store, begun: &begun, vain: w.vain, of: of}
		if list {
			noting.walks = w.walks
		}
		err = w.run(ctx, leased, noting, invalid, heartbeat.C)
		if errors.Is(err, keep.ErrNotLeader) {
			return nil, true, err
		}
		report(ctx, err)
		return begun, true, ctx.Err()
	}
	turn := func(list bool) func(keep.Job, bool) (bool, error) {
		return func(j keep.Job, inLine bool) (bool, error) {
			if at, had := joined[j.ID]; had && j.Revision <= at {
				return false, nil // it was due as well, and has had that turn since it was read
			}
			a := claim
			if inLine {
				a = take
			}
			round, claimed, err := visit(j, a, list, nil)
			if round == nil {
				return claimed, err
			}
			for _, o := range round.Versions {
				if err != nil {
					break
				}
				var had bool
				if _, had, err = visit(o, join, list, round); had {
					joined[o.ID] = o.Revision
				}
			}
			w.vain.Over(round)
			return claimed, err
		}
	}
	first := keep.Between{Changed: w.changed()}
	if w.walks != nil {
		search := turn(true)
		first.Search = func(j keep.Job) (bool, error) { return search(j, false) }
		first.More = func() bool { now, _ := w.walks.More(); return now }
		first.Vain = w.walks.Vain
		first.Title = func(ctx context.Context) (keep.Job, bool, error) {
			j, ok, err := w.walks.Next(ctx)
			if err != nil && !errors.Is(err, keep.ErrNotLeader) && ctx.Err() == nil {
				report(ctx, err) // it holds up nothing else
				err = nil
			}
			return j, ok, err
		}
	}
	var line keep.LineFunc
	if w.line != nil {
		line = func(ctx context.Context, rank int, had map[int64]bool) (keep.Job, bool, time.Duration, error) {
			if of, ok := fresh().(Liner); ok {
				for id := range joined { // whoever is behind them goes on
					had[id] = true
				}
				return of.Line(ctx, rank, had)
			}
			return keep.Job{}, false, 0, nil
		}
	}
	walked, left, err := w.store.WalkJobs(ctx, pageSize, first, turn(false), line)
	if w.line != nil {
		*w.line = left
	}
	return walked, handled, failed, errors.Join(err, storeErr)
}

// changed is a function that reports whether a wake came since it was called last, the
// first time since now. The steps of jobs send none, but what somebody presses does, on
// whatever server.
func (w worker) changed() func() bool {
	if w.wake == nil {
		return nil
	}
	_, seen := w.wake.take()
	return func() bool {
		_, now := w.wake.take()
		moved := now != seen
		seen = now
		return moved
	}
}

// notingStep is the step of a turn: one of its own, or in the round of another version (of). It
// notes the round that it makes. walks hears of those of the title
// that has its turn. If no source answered one, the job does not look again for the source:
// its title waits in the list, and while that goes on the list has it searched for
// (keep.Walks.PutsOff). A job that no source of its version answered keeps its question
// (keep.Unheard), also when it asks by itself later.
type notingStep struct {
	Step
	store *keep.Store
	begun **Round
	vain  *Vain // nil: nobody counts
	walks *keep.Walks
	of    *Round
}

func (s notingStep) Run(ctx context.Context, j keep.Job) Result {
	if s.walks == nil && j.Unheard().At.IsZero() {
		return s.step(ctx, j)
	}
	ctx, answers := core.WithSourceAnswers(ctx)
	r := s.step(ctx, j)
	did := r.Settle != nil || r.Verdict == Matched || r.Verdict == Downloading
	if s.walks != nil {
		s.walks.Stepped(j, answers, did, unasked(j, r))
	}
	if !did && answers.Noted() && !answers.Answered() {
		r.Source, r.Holds = time.Time{}, false
		r.Unheard = j.AsksAgain(answers, j.LeaseUntil.Add(-lease)) // it was claimed then
	}
	return r
}

func (s notingStep) step(ctx context.Context, j keep.Job) Result {
	if s.of != nil {
		return s.of.Join(ctx, s.Step, j)
	}
	nobody, err := s.store.Unattended(ctx, j)
	if err != nil {
		return Result{Err: err}
	}
	r := s.vain.Run(ctx, s.Step, j, j.PressedAt(nobody), j.LeaseUntil.Add(-lease)) // it was claimed then
	*s.begun = r.Round
	return r
}

// unasked is why a step that ended with r asked no source, for a list of titles.
func unasked(j keep.Job, r Result) keep.Passed {
	switch {
	case r.Verdict == Unreleased || r.Verdict == NoRelease: // or its loss comes first
		return keep.PassedUnwanted
	case r.Verdict == Renumbered:
		return keep.PassedUnknown
	case r.Rests && r.WaitNeed != "" && (j.Kind == keep.JobAdd || j.Kind == keep.JobRetry):
		return keep.PassedLine
	case r.Verdict == AccountUnreadable || r.Verdict == Retry && r.WaitAccountFP == "" && !r.Rests:
		return keep.PassedFailed
	} // else it waits with a release that it has already
	return keep.PassedBusy
}

// signal is a coalescing broadcast: next returns a channel closed by the
// first poke after it was taken, so a poke during work is never lost, and
// its generation counts the pokes, so one is seen even when the channel it
// closed was not the one waited on.
type signal struct {
	mu  sync.Mutex
	ch  chan struct{}
	gen uint64 // pokes so far
}

func newSignal() *signal { return &signal{ch: make(chan struct{})} }

func (s *signal) poke() {
	s.mu.Lock()
	close(s.ch)
	s.ch = make(chan struct{})
	s.gen++
	s.mu.Unlock()
}

func (s *signal) next() <-chan struct{} {
	ch, _ := s.take()
	return ch
}

// take returns, together, the channel the next poke closes and the number
// of pokes so far.
func (s *signal) take() (<-chan struct{}, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ch, s.gen
}

func (w worker) advance(ctx context.Context, j keep.Job, a action, r Result) (keep.Job, error) {
	return w.store.Advance(ctx, j, w.node, w.epoch, func(tx *keep.Store, current keep.Job, now time.Time, valid bool) (keep.Job, error) {
		adding := false
		_, fed := current.Fed()
		if (current.Kind == keep.JobSeason || current.Kind == keep.JobPutBack || current.Kind == keep.JobUpgrade) && (a == claim || a == join || a == finish) || fed && a == finish {
			open, err := tx.TitleDispatches(ctx, current.KeepID, current.TitleKey)
			if err != nil {
				return keep.Job{}, err
			}
			adding = slices.ContainsFunc(open, func(d keep.Dispatch) bool { return d.JobID == current.ID })
		}
		if valid && (a == claim || a == join) {
			// A job for a lost copy ends here if the loss is over, or the account
			// is not believed any more: nothing of it is sent.
			var err error
			if valid, err = tx.RepairClaimed(ctx, current, adding); err != nil {
				return keep.Job{}, err
			}
		}
		if valid && a == claim && w.walks != nil { // and not the turn in a round, which it was asked for
			if off, err := w.walks.PutsOff(ctx, tx, &current, now); err != nil || off {
				return current, err
			}
		}
		lists := false
		if a == finish && r.Verdict == NoRelease {
			var err error
			if lists, err = tx.ListOnly(ctx, current.KeepID); err != nil {
				return keep.Job{}, err
			}
		}
		next, ok := transition(current, event{action: a, node: w.node, now: now, current: valid, result: r, jitter: jitter(), adding: adding, listOnly: lists})
		if !ok {
			return keep.Job{}, keep.ErrStale
		}
		if valid && a == finish {
			if err := tx.RecordStep(ctx, current, next, SearchSaid(next, r), now); err != nil {
				return keep.Job{}, err
			}
		}
		if valid && a == finish && r.Publish != nil {
			if err := r.Publish(ctx, tx, current); err != nil {
				return keep.Job{}, err
			}
		}
		return next, nil
	})
}

// Only this goroutine writes job progress. Always drain the step before
// handing control back to the leadership loop. A wake (Unkeep, a new job,
// settings, a binding or rekey) checks this job's lease and revisions once;
// leadership loss cancels ctx.
func (w worker) run(ctx context.Context, j keep.Job, step Step, invalid <-chan struct{}, heartbeat <-chan time.Time) error {
	child, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan Result, 1)
	input := j
	input.Attempts = slices.Clone(j.Attempts)
	go func() { done <- step.Run(child, input) }()
	var err error
	var stalePoll bool
	// seenPrivate holds, for the whole claim, that the step saw the picked
	// release private: every result this claim writes carries it, a retry
	// written in place of a rolled-back one included (resolve stores it).
	var seenPrivate bool
	for err == nil {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-invalid:
			if w.wake != nil {
				invalid = w.wake.next()
			}
			w.seams.note("lease-check")
			err = w.store.CheckLease(ctx, j)
			stalePoll = errors.Is(err, keep.ErrStale)
		case <-heartbeat:
			if err = w.store.CheckLease(ctx, j); err != nil {
				stalePoll = errors.Is(err, keep.ErrStale)
				continue
			}
			j, err = w.advance(ctx, j, renew, Result{})
			if err == nil && j.Status != keep.JobRunning {
				err = keep.ErrStale
			}
		case r := <-done:
			if r.Release != nil {
				defer r.Release()
			}
			seenPrivate = seenPrivate || r.PickPrivate
			if r.Verdict == Renumbered {
				w.looks.add(j.TitleKey)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			bound := r.Publish != nil
			if r.Settle != nil {
				in := *r.Settle
				in.Jitter, in.Search = jitter(), r.Search
				var s keep.Settled
				s, err = w.store.SettleDispatch(ctx, keep.Settler{Node: w.node, Epoch: w.epoch, Owner: j}, in, Continuation(r))
				bound = s.Bound
			} else {
				_, err = w.advance(ctx, j, finish, r)
			}
			if bound && err == nil && w.ended != nil {
				// Others of its show may have their file in the same torrent.
				report(ctx, w.store.AskShow(ctx, j.KeepID))
			}
			if r.Publish != nil && r.Settle == nil && errors.Is(err, keep.ErrStale) || r.Settle != nil && (errors.Is(err, keep.ErrStale) || errors.Is(err, keep.ErrNotFound)) {
				// Publication or settlement rolled back (a settlement's row is
				// left for a later one). Retry only under the original lease and
				// epoch so a successor can never be parked by the old worker.
				_, err = w.advance(ctx, j, finish, Result{Verdict: Retry, PickPrivate: seenPrivate})
			}
			return err
		}
	}
	stop()
	r := <-done
	if r.Release != nil {
		defer r.Release()
	}
	if stalePoll && ctx.Err() == nil && r.Settle != nil {
		// An add that was sent has its answer: it is recorded also when nobody
		// wants the title any more. Of a job that is out of date in another way
		// it is ErrStale, and the open add is read later.
		in := *r.Settle
		in.Jitter, in.Search = jitter(), r.Search
		if _, settleErr := w.store.SettleDispatch(ctx, keep.Settler{Node: w.node, Epoch: w.epoch, Owner: j}, in, Continuation(r)); settleErr != nil && !errors.Is(settleErr, keep.ErrStale) && !errors.Is(settleErr, keep.ErrNotFound) {
			return settleErr
		}
	}
	if stalePoll && ctx.Err() == nil {
		// Only a changed setting or binding can still have our live lease.
		// Advance fences deletion, supersession, expiry and a new leader.
		if _, closeErr := w.advance(ctx, j, cancel, Result{}); closeErr != nil && !errors.Is(closeErr, keep.ErrStale) {
			return closeErr
		}
	}
	return err
}

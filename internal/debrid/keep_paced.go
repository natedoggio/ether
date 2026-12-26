package debrid

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// KeepNeed is what Keep knows of an add before it has a release for it.
type KeepNeed struct {
	Download    bool // it is of a release that the account does not hold cached
	MayDownload bool // nobody knows that yet, and downloads are allowed
	Unattended  bool // nobody waits for it (KeepAdd.Unattended)
}

// keepBusyWait is how soon an account is asked again on which something else is under way.
const keepBusyWait = 2 * time.Second

// KeepAddIn is how long the account can take no such add, zero if it may take one now as far
// as is known: a duration, for whoever asks can go by another clock. Nothing is taken for that, so
// a title can wait without a search of its own (match.whoTakes). It costs no request, but that
// an account is counted, once a minute at most, if nothing else keeps an add from it that nobody
// waits for and that may need a download place (keepWaitsForPlace).
// What nobody knows of the release is taken to be as it was with the last add there: hinted as
// cached or not. Real-Debrid takes three a minute without a hint, and most indexers give none.
func (s *Service) KeepAddIn(ctx context.Context, providerID string, need KeepNeed) time.Duration {
	e, now := s.entryByID(providerID), s.now()
	if e == nil || e.api == nil {
		return 0
	}
	if err := e.blocked(now); err != nil {
		return max(0, core.SourceRetryAt(e.keepPaused(err)).Sub(now))
	}
	k, kind := e.keepKnown(), e.config().Kind
	if keepServerOf(e.p) != nil { // it takes no add, and has no pace but that of its requests
		until := later(e.api.backgroundFrom(), e.api.readsPausedUntil())
		if e.playWaiting() {
			until = later(until, now.Add(keepBusyWait))
		}
		return max(0, until.Sub(now))
	}
	hinted := !need.Download && k.lastHinted()
	download := need.Download || need.MayDownload && !hinted
	until := later(e.api.roomFrom(keepAddRequests(kind, readyPolls)), e.api.readsPausedUntil())
	e.mu.Lock()
	until = later(until, e.addsUntil)
	e.mu.Unlock()
	if e.playWaiting() {
		until = later(until, now.Add(keepBusyWait))
	}
	pace, _ := keepPaceFor(kind, hinted)
	if need.Unattended {
		pace = pace.unattended()
	}
	st, err := s.readKeepState(ctx, e)
	ahead, cerr := s.keepAhead(ctx)
	if err == nil && cerr == nil { // else the add says it
		there := now.Add(ahead)
		st.Sends, st.Uncached = keepWindow(slices.Clone(st.Sends), there, time.Minute), keepWindow(slices.Clone(st.Uncached), there, time.Hour)
		played := 0
		if download && pace.uncachedShare > 0 && s.db != nil {
			played, _ = s.playUncachedAdds(ctx, e, now) // else the add says it
		}
		minute, hour := e.keepSlots(&st, pace, played, there)
		if until = later(later(until, minute.Add(-ahead)), st.Until); download { // and its wait after refused adds
			until = later(until, hour.Add(-ahead))
		}
	}
	if kind == config.DebridRealDebrid {
		add := core.WithKeepAdd(keepOwnLane(ctx))
		if pace.own {
			add = context.WithValue(add, keepOwnPaceKey{}, true)
		}
		if err := e.api.addReady(hintedAdd(add, hinted)); err != nil {
			at := core.SourceRetryAt(err)
			if at.IsZero() {
				at = now.Add(keepBusyWait)
			}
			until = later(until, at)
		}
	}
	until = later(until, k.turnedUntil(download))
	if need.Unattended && (need.Download || need.MayDownload) { // also what is hinted as cached
		if until.After(now) {
			place, _ := k.placeAt(now)
			until = later(until, place)
		} else {
			until = s.keepWaitsForPlace(ctx, e, k)
		}
	}
	return max(0, until.Sub(now))
}

// keepAddRequests is how many requests see one add of Keep through there.
func keepAddRequests(kind string, polls int) int {
	switch kind {
	case config.DebridRealDebrid:
		return keepRDAddReads
	case config.DebridTorBox:
		return keepTorBoxAddRequests
	case config.DebridOffcloud:
		return keepOffcloudAddRequests
	case config.DebridAllDebrid:
		return 2 + polls // two lists at most and the polls
	}
	return 0
}

// An account that says something else to an add than KeepAddIn did would be asked by the same
// title again and again, with a search each time. So what it says is kept until the time that it
// names, and for a minute at least, longer each time in a row.
const (
	keepTurnedWait = time.Minute
	keepTurnedMost = 10 * time.Minute
)

// keepTurned is an account that takes no add for now, for a reason that nothing else here knows.
type keepTurned struct {
	until time.Time
	wait  time.Duration
}

// noteTurned keeps that the account took nothing, if KeepAddIn does not know why. After an add
// that left it is as if it never had.
func (s *Service) noteTurned(ctx context.Context, providerID string, req KeepAdd, rcpt KeepReceipt, err error) {
	e := s.entryByID(providerID)
	if e == nil {
		return
	}
	k := e.keepKnown()
	if rcpt.Sent {
		k.mu.Lock()
		k.turned = [2]keepTurned{}
		k.mu.Unlock()
		return
	}
	switch KeepPreSendOf(err) {
	case KeepPreSendLater, KeepPreSendWait, KeepPreSendUnread, KeepPreSendUnnamed:
	default:
		return // that is of the release, or ends the step
	}
	if err == nil || rcpt.Outcome != KeepUnsent {
		return
	}
	download := KeepNeedsDownload(err)
	if s.KeepAddIn(ctx, providerID, KeepNeed{Download: download, Unattended: req.Unattended}) > 0 {
		return
	}
	now, at := s.now(), core.SourceRetryAt(err)
	k.mu.Lock()
	defer k.mu.Unlock()
	t := &k.turned[boolInt(download)]
	t.wait = min(max(2*t.wait, keepTurnedWait), keepTurnedMost)
	t.until = later(at, now.Add(t.wait))
}

// turnedUntil is until when noteTurned has it that the account takes no add, or no download.
func (k *keepKnown) turnedUntil(download bool) time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	until := k.turned[0].until
	if download {
		until = later(until, k.turned[1].until)
	}
	return until
}

// asksAgain forgets that, after an edit of the accounts.
func (k *keepKnown) asksAgain() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.turned = [2]keepTurned{}
}

// lastWas keeps whether the last add of Keep there was hinted as cached. One that is not counts
// also if it had to wait: else the account would be taken for free for as long as it takes none.
func (k *keepKnown) lastWas(hinted bool) {
	k.mu.Lock()
	k.hinted = hinted
	k.mu.Unlock()
}

func (k *keepKnown) lastHinted() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.hinted
}

package debrid

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// keepPace is Keep's add allowance on one account of a provider kind, on
// top of the provider's own pacing that Play's adds use too, or in its place
// (own). Its windows
// live in Keep's state row, so every node shares them and a restart keeps
// them. Play never reads them.
type keepPace struct {
	perMinute int  // Keep's adds a minute; 0: only the provider's pacing applies
	own       bool // they take no place in the window that paces Play's adds
	spaced    bool // Real-Debrid: the cached-add spacing between Keep's adds
	// TorBox: Keep's uncached adds an hour, less what Play used in it but
	// never under the least, and the account's uncached adds an hour
	// (Play's and Keep's) past which Keep sends none.
	uncachedShare, uncachedLeast, uncachedTotal int
}

// Keep's numbers. Each is sourced; where a provider limit is shared with
// Play, Keep takes at most half of it (our choice), and Play never counts
// Keep's use. Kinds without a sourced number have no entry: Keep stays
// off there (SetKeepAdds refuses them).
//
//	Real-Debrid, with a cached hint: Play's cached-add pace, 24 a minute
//	at least 2.5 s apart, in Keep's own window (Play's hinted window is
//	separate and untouched). Without a hint: Play's add ledger keeps
//	Keep's adds 20 s apart (the measured add spacing), as on beta.
//	Keep's other requests: 60 a minute in a window of their own, one at a
//	time and none while a Play's runs or waits. With Play's 120, and the 60
//	adds (Play's 12 and 24 with a hint, Keep's 24), that is at most 240 of
//	the 250 a minute the service allows. The other ten are for other
//	programs on the account. An add leaves only while the window has room
//	for the five requests that see it through: its item, the choice of its
//	files, the item again, the files for the title and a link. More adds
//	than that would leave items that nobody has the requests to finish.
//	TorBox: 80 adds a minute (a reference client's measured per-endpoint
//	limit, and under 125, half the 250 requests a minute the reference
//	clients pace at). Uncached adds: 45 of the provider's 60 an hour per
//	key (the owner's choice), less what plays used of them in that hour,
//	and 30 at the least; none while Play's and Keep's together reach 60.
//	The other 15 are for plays. An add that finds its torrent cached is
//	none of them, and while the hour has no room Keep asks which torrents
//	the account holds cached and adds those alone. All of Keep's requests together are 125 a
//	minute (keepRequestsPerMinute), and an add leaves only while there is
//	room for the four that it takes: itself, its item twice and a link. One
//	that nobody could look at any more would count as a download.
//	Offcloud: 125 adds a minute (half the reference clients' 250), and the
//	same rule for the five requests of an add.
//	Shared minute windows (Real-Debrid without a hint, and the 12 adds
//	a minute of Debrid-Link and Torrin) model the provider's rate, so
//	Keep's adds count in them; Keep takes at most its background share, a
//	third (4 of 12), under the half rule, and none while a Play waits,
//	which leaves Play at least the other 8.
//	AllDebrid: 30 adds and 200 other requests a minute in windows of
//	Keep's own (its list, item and files for each add, and its readings of
//	the account), together under half of the 500 a minute that reference
//	clients pace at; the provider allows 600. Play keeps its 12 and 120. An
//	add leaves only while fewer than 15 of the 30 active magnets the
//	provider allows are downloading (keepADActiveShare). One request of
//	Keep's runs at a time, none while a Play waits, and a pause for too many
//	requests holds both.
//	What nobody waits for leaves one of TorBox's downloads an hour, and of
//	whatever an account downloads at a time one place (keep_place.go).
const (
	keepTorBoxAddsPerMinute   = 80
	keepTorBoxUncachedShare   = 45
	keepTorBoxUncachedLeast   = 30
	keepTorBoxUncachedPerHour = 60
	keepOffcloudAddsPerMinute = 125
	keepADActiveShare         = 15
	keepADAddsPerMinute       = 30
	keepADReadsPerMinute      = 200
	keepRDReadsPerMinute      = 60
	keepRDAddReads            = 5
	keepTorBoxAddRequests     = 4
	keepOffcloudAddRequests   = 5
)

func keepPaceFor(kind string, hinted bool) (keepPace, bool) {
	switch kind {
	case config.DebridRealDebrid:
		if hinted {
			return keepPace{perMinute: rdHintedAddsPerMinute, own: true, spaced: true}, true
		}
		return keepPace{}, true
	case config.DebridTorBox:
		return keepPace{perMinute: keepTorBoxAddsPerMinute, uncachedShare: keepTorBoxUncachedShare, uncachedLeast: keepTorBoxUncachedLeast, uncachedTotal: keepTorBoxUncachedPerHour}, true
	case config.DebridOffcloud:
		return keepPace{perMinute: keepOffcloudAddsPerMinute}, true
	case config.DebridAllDebrid:
		return keepPace{perMinute: keepADAddsPerMinute, own: true}, true
	}
	return keepPace{}, false // unmeasured: Debrid-Link, Premiumize, Debridge, Torrin, plugins
}

// unattended is the pace of an add that nobody waits for: it leaves one download of the hour.
func (p keepPace) unattended() keepPace {
	if p.uncachedShare > 1 {
		p.uncachedShare, p.uncachedLeast, p.uncachedTotal = p.uncachedShare-1, p.uncachedLeast-1, p.uncachedTotal-1
	}
	return p
}

// keepAhead is how far the database's clock is before this server's. What Keep sent on an
// account is written by it, for another server may go on with it.
func (s *Service) keepAhead(ctx context.Context) (time.Duration, error) {
	if s.db == nil || s.clocked {
		return 0, nil
	}
	ms, err := store.ClockMillis(ctx, store.DialectOf(s.db), s.db)
	if err != nil {
		return 0, fmt.Errorf("debrid: read the database clock: %w", err)
	}
	return time.UnixMilli(ms).Sub(s.now()), nil
}

// ErrKeepUnmeasured is a provider kind without sourced numbers for Keep.
var ErrKeepUnmeasured = errors.New("debrid: no measured Keep pace for this provider")

// errKeepPaced is Keep's own allowance used up for now.
var errKeepPaced = fmt.Errorf("debrid: Keep's add allowance on this account is used for now: %w", core.ErrWaitingForSlot)

// errKeepDownload is that of an add which would have to be downloaded there, and which has no
// place for that.
var errKeepDownload = fmt.Errorf("no download may start there now: %w", errKeepPaced)

func keepDownloadUntil(kind string, until time.Time) error {
	return &core.SourceCooldownError{Account: kind, Until: until, Cause: errKeepDownload}
}

// KeepNeedsDownload reports that an add waits, by its error, for the account to start another
// download. One of a release that the account holds cached would not.
func KeepNeedsDownload(err error) bool { return errors.Is(err, errKeepDownload) }

func keepPacedUntil(kind string, until time.Time) error {
	return &core.SourceCooldownError{Account: kind, Until: until, Cause: errKeepPaced}
}

// keepOwnPaceKey marks a Keep add paced by Keep's own window (keepPace.own).
// Play's, in memory or in Real-Debrid's add ledger, does not count it.
type keepOwnPaceKey struct{}

func keepOwnPaced(ctx context.Context) bool {
	own, _ := ctx.Value(keepOwnPaceKey{}).(bool)
	return own && keepTicketOf(ctx) != nil
}

// reserveKeepAdd takes one add from Keep's allowance on e, and an uncached
// add when download may add an uncached torrent. It returns the
// reservation's time, by the database's clock, for refundKeepAdd, zero when nothing was taken; starts says that only the
// download has no place.
func (s *Service) reserveKeepAdd(ctx context.Context, e *entry, pace keepPace, download bool, now time.Time) (reserved time.Time, starts bool, err error) {
	uncached := download && pace.uncachedShare > 0
	if pace.perMinute == 0 && !uncached {
		return time.Time{}, false, nil
	}
	var playUncached int
	if uncached {
		if s.db == nil {
			// Play's uncached adds are counted from the claims record.
			return time.Time{}, true, keepDownloadUntil(e.config().Kind, now.Add(time.Hour))
		}
		n, err := s.playUncachedAdds(ctx, e, now)
		if err != nil {
			return time.Time{}, false, err
		}
		playUncached = n
	}
	ahead, err := s.keepAhead(ctx)
	if err != nil {
		return time.Time{}, false, err
	}
	now = now.Add(ahead)
	var wait time.Time
	paced := keepPacedUntil
	err = s.updateKeepState(ctx, e, func(st *keepAdmissionState) bool {
		st.Sends = keepWindow(st.Sends, now, time.Minute)
		st.Uncached = keepWindow(st.Uncached, now, time.Hour)
		minute, hour := e.keepSlots(st, pace, playUncached, now)
		if wait = minute; uncached {
			if wait, starts = later(wait, hour), minute.IsZero() && !hour.IsZero(); !hour.IsZero() {
				paced = keepDownloadUntil
			}
		}
		if !wait.IsZero() {
			return false
		}
		if pace.perMinute > 0 {
			st.Sends = append(st.Sends, now)
		}
		if uncached {
			st.Uncached = append(st.Uncached, now)
		}
		return true
	})
	if err != nil {
		return time.Time{}, false, err
	}
	if !wait.IsZero() {
		return time.Time{}, starts, paced(e.config().Kind, wait.Add(-ahead))
	}
	return now, false, nil
}

// keepSlots is until when Keep's allowance has no place for an add, and until when for one
// that has to be downloaded; zero for a place that is free. st is of now (keepWindow).
func (e *entry) keepSlots(st *keepAdmissionState, pace keepPace, playUncached int, now time.Time) (minute, hour time.Time) {
	spacing := time.Duration(0)
	if pace.spaced && e.api != nil {
		e.api.mu.Lock()
		spacing = e.api.hintedAddSpacing
		e.api.mu.Unlock()
	}
	sends, uncached := st.Sends, st.Uncached
	if n := len(sends); pace.perMinute > 0 && n >= pace.perMinute {
		minute = sends[n-pace.perMinute].Add(time.Minute)
	}
	if n := len(sends); spacing > 0 && n > 0 && now.Before(sends[n-1].Add(spacing)) {
		minute = later(minute, sends[n-1].Add(spacing))
	}
	share := max(pace.uncachedShare-playUncached, pace.uncachedLeast)
	if n := len(uncached); share > 0 && n >= share {
		if hour = uncached[n-share].Add(time.Hour); n < pace.uncachedShare && hour.After(now.Add(time.Minute)) {
			hour = now.Add(time.Minute) // the plays that took of the share leave the hour before
		}
	}
	if pace.uncachedTotal > 0 && len(uncached)+playUncached >= pace.uncachedTotal {
		// Play's adds leave the window as the hour passes.
		hour = later(hour, now.Add(time.Minute))
	}
	return minute, hour
}

// refundKeepAdd gives back a reservation no add request used.
func (s *Service) refundKeepAdd(ctx context.Context, e *entry, at time.Time) error {
	if at.IsZero() {
		return nil
	}
	return s.updateKeepState(ctx, e, func(st *keepAdmissionState) bool {
		changed := false
		drop := func(times []time.Time) []time.Time {
			if i := slices.IndexFunc(times, at.Equal); i >= 0 {
				changed = true
				return slices.Delete(times, i, i+1)
			}
			return times
		}
		st.Sends, st.Uncached = drop(st.Sends), drop(st.Uncached)
		return changed // nothing to give back (already given, or expired): no write
	})
}

// keepUncachedHour settles the place at of an add in the account's hour of uncached adds:
// an add that found its torrent cached has none, and one that was let go as cached and
// downloads takes it.
func (s *Service) keepUncachedHour(ctx context.Context, e *entry, at time.Time, takes bool) error {
	err := s.updateKeepState(ctx, e, func(st *keepAdmissionState) bool {
		i := slices.IndexFunc(st.Uncached, at.Equal)
		switch {
		case takes == (i >= 0):
			return false
		case takes:
			st.Uncached = append(st.Uncached, at)
			slices.SortFunc(st.Uncached, time.Time.Compare)
		default:
			st.Uncached = slices.Delete(st.Uncached, i, i+1)
		}
		return true
	})
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrKeepRecord, err)
	}
	return err
}

// keepUncachedQuery counts an account's uncached adds since a time, Keep's
// own lanes left out.
const keepUncachedQuery = `SELECT COUNT(*) FROM debrid_claims WHERE account_fp=? AND sent_at>=? AND cached_only=0
AND state NOT IN ('refused','not-added') AND outcome<>'ready' AND lane NOT IN (?,?)`

// playUncachedAdds counts the account's adds in the last hour that were
// not Keep's, may have added an uncached torrent, and were sent: the
// claims record, as committed.
func (s *Service) playUncachedAdds(ctx context.Context, e *entry, now time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, keepUncachedQuery, e.accountFP(), now.Add(-time.Hour).UnixMilli(), "keep-add", "kept-put-back").Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("debrid: count uncached adds: %w", err)
	}
	return n, nil
}

// keepWindow are the times that count at now, in order: an older server wrote them by its own
// clock.
func keepWindow(times []time.Time, now time.Time, span time.Duration) []time.Time {
	slices.SortFunc(times, time.Time.Compare)
	return slices.DeleteFunc(times, func(at time.Time) bool { return !now.Before(at.Add(span)) || at.After(now.Add(span)) })
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

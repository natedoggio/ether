package match

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

func (p *pass) execute(ctx, long context.Context, j keep.Job, t *core.Title, profile string, d decision, now time.Time) (out runner.Result) {
	own, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	if len(own) != 0 {
		// BeginDispatch admits at most one open add per title of a keep. A
		// finished one of this job was decided before the search (ownAdd).
		if own[0].Downloading(j.ID) {
			r := d.result
			r.Verdict = runner.Downloading
			return r
		}
		return runner.Result{Err: keep.ErrTitleAddOpen}
	}
	stopped, err := p.Store.StoppedAdds(ctx)
	if err != nil {
		return runner.Result{Err: err}
	}
	rooms, err := p.rooms(ctx, now)
	if err != nil {
		return runner.Result{Err: err}
	}
	open, err := p.Store.OpenAdds(ctx, hashes(d.candidates))
	if err != nil {
		return runner.Result{Err: err}
	}
	w := walk{stopped: stopped, open: open, offers: d.offers, rooms: rooms, released: t.Released, profile: profile, put: d.put, learned: map[int]time.Time{}, no: map[int]bool{}, uncached: map[int]bool{}, left: d.unread, unread: d.unread != nil, closed: map[string]closed{}, any: p.hunts(j, now) == takesAny}
	if w.stored, err = p.storedNZBs(ctx, d.candidates); err != nil {
		return runner.Result{Err: err}
	}
	w.there = w.unread && !w.any && !p.readLong()
	w.asking = debrid.WithKeepRequests(ctx, servedRequests)
	p.stood = p.takeNow(ctx, j)
	defer func() {
		if !w.more {
			out.WaitSkip = w.saidNo(out.WaitAccountFP)
		}
		if out.WaitEnds = w.ends; out.WaitNeed == "" { // in line the leader sees to the accounts itself
			out.WaitEnds = w.endOf(out.WaitAccountFP)
		}
		out.StepsOut = out.WaitNeed != "" && out.Settle == nil && p.handsOut(ctx, j, out, w.named)
		if at := core.SourceRetryAt(out.Err); out.WaitNeed == "" && out.WaitAccountFP != "" && at.After(now) {
			for _, ends := range []time.Time{out.WaitEnds, now.Add(24 * time.Hour)} {
				if ends.After(now) && ends.Before(at) { // nobody hands it out before
					out.Err, at = &core.SourceCooldownError{Until: ends, Cause: out.Err}, ends
				}
			}
		}
	}()
	for {
		tried := len(w.learned)
		r, on := p.try(ctx, long, j, t, d, &w, now)
		if p.took != nil {
			p.wentPast(j)
			return r // a copy that is there ends the walk, whatever was said before it
		}
		if !on && p.goesPast(&w, r, len(w.learned) > tried) {
			if on = true; w.off == nil {
				w.off = &r
			}
		}
		if !on {
			if len(w.met) > 0 && j.Reason != keep.ReasonPicked && j.Kind != keep.JobSeason && !p.repairs { // else its record names the one release
				var record Resume
				_ = json.Unmarshal([]byte(r.ResumeRelease), &record)
				for _, hash := range w.met {
					record = record.waitsFor(hash)
				}
				r.ResumeRelease = record.encode()
			}
			r.Unread = w.left != nil && p.nzbs()
			if w.off != nil && r.WaitAccountFP == "" { // the torrents still wait for it
				r.WaitProviderID, r.WaitAccountFP, r.ReleaseDate = w.off.WaitProviderID, w.off.WaitAccountFP, w.off.ReleaseDate
			}
			if !w.rooms.none.IsZero() && r.WaitAccountFP == "" { // or for a full one
				p.nameFull(&r, &w, "")
			}
			if s := w.paused; s != nil && r.WaitAccountFP == "" && r.Verdict == runner.Retry && r.Settle == nil {
				need := ""
				if core.SourceRetryAt(r.Err).Equal(s.until) {
					need = s.need()
				}
				p.nameWait(&r, s.a, need, w.released)
			}
			return r
		}
		if (j.Kind == keep.JobSeason || p.repairs) && w.passed != nil {
			// Nobody waits for the time it may be tried again: the season has
			// other releases, and a repair is begun anew then.
			if !w.rooms.soon.IsZero() {
				return p.waitForRoom(j, r, &w, w.passed, w.again)
			}
			note(&r, keep.HeldNote(w.passed.ID, w.passed.TorrentInfoHash(), w.again))
			r.Verdict, r.Err, r.Found = runner.Exhausted, nil, ""
			return r
		}
	}
}

// goesPast is the one place that says whether a walk goes on that would end with r, for what
// the accounts said of a torrent or because none takes one: as long as there can be something
// that needs no account to take an add. That is what another version has or gets, whatever
// was said. An NZB has its turn too if accounts only take no add now. While one that cannot
// be read may have the title, or a setting keeps torrents from being tried, it waits as they
// do. An upgrade that holds out no more goes on after each release that it tried: the best that
// some account takes now is what it wants.
func (p *pass) goesPast(w *walk, r runner.Result, tried bool) bool {
	off := r.Verdict == runner.AddsOff
	if w.any {
		return tried && (off || w.said) && r.Verdict != runner.Refused
	}
	if w.off != nil || !off && !w.said || r.Verdict == runner.Refused { // that is noted, and the next step is due now
		return false
	}
	nzbs := w.paces || off && p.nzbs()
	w.there = !nzbs
	return nzbs || len(p.others) > 0
}

// readLong reports that the job has waited that long for an account.
func (p *pass) readLong() bool {
	return p.nzbs() && p.job.Reason == keep.ReasonAccountUnreadable && !p.job.WaitingSince.IsZero() && p.now.Sub(p.job.WaitingSince) >= keep.UnreadHolds
}

var errPassedOver = errors.New("keep: every account that could take the release refused it or has its torrent")

// walk is what one step learns on its way down the candidates.
type walk struct {
	asking   context.Context // the step's, with what it may ask of services without items
	cut      bool            // it could not ask one of them for all
	profile  string
	stopped  map[keep.OpenContent]bool // other titles' adds stopped at their file selection
	offers   map[string]decision       // decision.offers
	open     map[string][]string       // torrents with an open add and its accounts, stopped ones aside
	rooms    rooms
	learned  map[int]time.Time    // the candidates that cannot be taken now, and when again if that is known
	no       map[int]bool         // those of them that no account will take
	uncached map[int]bool         // those of them that only services without items were asked for (onlyServed)
	passed   *core.Release        // the first torrent among them that an account may take later
	why      error                // what keeps it from being taken now
	again    time.Time            // when one of them may be tried again
	left     error                // an account that might take one cannot be read
	off      *runner.Result       // the torrents wait for accounts, and why: only what needs no add is left (goesPast)
	there    bool                 // and of that only what another version has
	any      bool                 // no release waits for an account that another one waits for (takesAny)
	said     bool                 // the last try ended with what the accounts said, and nothing was sent
	paces    bool                 // and they only take no add now, with an NZB in the list
	paused   *accountStand        // the first paused account that releases wait for which another one refused
	waits    bool                 // left: a release that was tried waits for it
	unasked  bool                 // there is a torrent that no account said no to
	unread   bool                 // an account the title waits for cannot be read: only NZBs are left
	nzbs     time.Time            // until when no NZB at all is tried
	stored   map[int]bool         // the candidates that are NZBs in the store
	closed   map[string]closed    // the indexers that hand out no NZB today to whom it is for
	released time.Time            // the title
	more     bool                 // there are torrents that no account was asked for
	ends     time.Time            // when something ends that is no wait for an account
	pauses   map[string]time.Time // and the pause of each account
	named    map[string]time.Time // as it said itself last
	noes     map[string]bool      // the accounts, whether one took nothing of all that was tried (heard)
	sent     map[string]bool      // and whether it said so to an add
	put      string               // decision.put: it can go to an account, but nothing was found with it
	met      []string             // the torrents that an account said it has or gets, though no list showed it (Resume.Waits)
}

// mayOpen reports whether an indexer that hands out no NZB now can do so another day.
func (w *walk) mayOpen() bool {
	for _, c := range w.closed {
		if !c.never {
			return true
		}
	}
	return false
}

func (s *Sources) jitter() float64 {
	if s.Jitter != nil {
		return s.Jitter()
	}
	return rand.Float64()
}

// waitsUnread reports that the job waits for an account that keeps every torrent from
// being tried, as it cannot be read. After a no it does so for as long as for any that
// cannot be asked, unless there is a torrent that somebody else may still take.
func (w *walk) waitsUnread(j keep.Job, now time.Time) bool {
	until := j.WaitsForOthers()
	return j.TriesLeft(0) && (w.unasked || until.IsZero() || until.After(now))
}

// heard notes what each account was in the end for a release that was tried. One says no if it
// was asked and does not take it, or if its answer to an add of this very release still holds.
// One that is free, full, paused or unread says none, and then none in this whole search.
func (w *walk) heard(of []accountStand) {
	if w.noes == nil {
		w.noes, w.sent, w.pauses, w.named = map[string]bool{}, map[string]bool{}, map[string]time.Time{}, map[string]time.Time{}
	}
	for _, s := range of {
		no, sent := false, false
		switch s.is {
		case saidNoToIt, hasIt, noAddLeft:
			no, sent = true, true
		case keptOut, unfinished, stoppedIt, holdsIt, refusesIt, takesNone, trialStays:
			no = true
		case notCached:
			no = s.until.IsZero() // else it said nothing
		}
		account := s.a.Fingerprint
		switch s.is {
		case isPaused:
			w.pauses[account] = sooner(w.pauses[account], s.until)
			w.named[account] = cmp.Or(core.SourceRetryAt(s.why), s.until)
		case hasIt, keptOut, holdsIt:
			w.ends = sooner(w.ends, s.until)
		}
		before, met := w.noes[account]
		w.noes[account], w.sent[account] = no && (before || !met), w.sent[account] || sent
	}
}

// endOf is when something ends that the title waits for beside the account that it names.
func (w *walk) endOf(named string) time.Time {
	ends := w.ends
	for account, until := range w.pauses {
		if account != named {
			ends = sooner(ends, until)
		}
	}
	return ends
}

// saidNo are the accounts that said no and nothing else, but never the one that the title waits
// for now (keep.SkipOf).
func (w *walk) saidNo(waitsFor string) string {
	noes := map[string]bool{}
	for account, no := range w.noes {
		if no && account != "" && account != waitsFor {
			noes[account] = w.sent[account]
		}
	}
	return keep.SkipOf(noes)
}

// try takes the first candidate the job may still send to the accounts.
// It goes on (true) past a release that has no answer to keep: one whose
// add for another title is stopped at its file selection on an account, or
// that failed or stalled on one not long ago, when no other account took it
// (nothing is noted, the title may take it once that has ended), and one
// whose refusal the job's history has no room for, which would be asked for
// again every time.
func (p *pass) try(ctx, long context.Context, j keep.Job, t *core.Title, d decision, w *walk, now time.Time) (r runner.Result, on bool) {
	r = d.result
	r.Attempts = slices.Clone(r.Attempts)
	w.said, w.paces = false, false
	var held time.Time // the earliest a release passed over may be tried again
	stopHeld := func() runner.Result {
		r.Verdict, r.Err, r.Found, r.SelectionStop, r.StopUntil = runner.Unverified, nil, "", keep.StopHeld, held
		return r
	}
	all, nzbs, eligible := p.choices(j, d.candidates, w, now)
	i, again, holds := next(all, p.hunts(j, now))
	if i < 0 && !w.cut {
		p.wentPast(j)
	}
	w.more = false
	for at, c := range all { // torrents
		if d.candidates[at].Protocol == core.ProtocolUsenet {
			continue
		}
		w.more = w.more || at != i && c.state == canGo
		if _, known := w.learned[at]; !known && w.rooms.none.IsZero() && !c.until.IsZero() {
			w.ends = sooner(w.ends, c.until) // it is noted
		}
	}
	r.Goes = nzbs // with no torrent to be had it can go on
	unread := func(err error) runner.Result {
		r.Verdict, r.Err, r.Found = runner.AccountUnreadable, err, ""
		return r
	}
	var waiting *core.Release // the first torrent that may be taken later
	var behind *core.Release  // an NZB nothing waits for, but the job itself if nothing else is left
	if i < 0 {
		for at, c := range all {
			rel := &d.candidates[at]
			switch _, known := w.learned[at]; {
			case c.until.IsZero():
			case rel.Protocol != core.ProtocolUsenet:
				if waiting == nil {
					waiting = rel
				}
				if !known {
					held = sooner(held, c.until)
				}
			case c.state != waits && c.state != busy:
				if behind == nil {
					behind = rel
				}
			default:
				// It is waited for. What the accounts wait for has its own
				// rhythm, and is not looked at later than by that.
				if w.left != nil {
					again = sooner(again, now.Add(time.Hour))
				}
				if w.off != nil {
					wait := core.SourceRetryAt(w.off.Err)
					if !wait.After(now) {
						wait = now.Add(keep.HeldFor)
					}
					again = sooner(again, wait)
				}
				return p.waitFor(r, rel, again), false
			}
		}
	}
	if i < 0 && w.off != nil {
		return *w.off, false
	}
	if i < 0 && w.left != nil && (w.there || w.waits || w.waitsUnread(j, now)) {
		return unread(w.left), false
	}
	if i < 0 && waiting != nil && !w.rooms.soon.IsZero() {
		return p.waitForRoom(j, r, w, waiting, again), false
	}
	if i < 0 && w.passed != nil {
		// The other title may stay stopped for long: try again as rarely as
		// for a release passed over.
		r.Verdict, r.Found, r.FoundContent = runner.Retry, w.passed.ID, w.passed.TorrentInfoHash()
		r.Err = &core.SourceCooldownError{Until: again, Cause: w.why}
		return r, false
	}
	if i < 0 && holds && behind == nil {
		if r.Verdict, r.Found = runner.Retry, ""; again.IsZero() && w.mayOpen() {
			return r, false // nobody knows when: it is asked at each look
		} else if again.IsZero() {
			again = j.UpgradeLook(now)
		}
		r.Err = &core.SourceCooldownError{Until: again, Cause: errPassedOver}
		return r, false
	}
	if i < 0 && !held.IsZero() && !holds {
		return stopHeld(), false
	}
	if behind != nil {
		return p.waitFor(r, behind, again), false
	}
	if i < 0 {
		_, fed := j.Fed()
		r.Verdict, r.ResumeRelease = runner.NoRelease, keep.OnlyWaits(r.ResumeRelease)
		switch {
		case len(w.closed) > 0 && (fed || j.Reason == keep.ReasonPicked) || p.up != nil && w.mayOpen():
			r.Verdict = runner.Retry // it does not search, and what it has is still good
		case len(w.closed) > 0 && p.up == nil: // it searches again as after any search
			if slices.ContainsFunc(all, func(c choice) bool { return c.state == canGo || c.state == unproven }) {
				r.Source = sooner(r.Source, j.CreatedAt.Add(waitsBetter)) // that is held up no longer
			}
		case (eligible || !j.TriesLeft(0)) && !w.anyUncached():
			r.Verdict = runner.Exhausted
		}
		if r.Search != nil { // it chose nothing
			r.Search = &keep.HistorySearch{Found: r.Search.Found, Coverage: r.Search.Coverage, Missing: r.Search.Missing}
		}
		return r, false
	}
	rel := d.candidates[i]
	w.learned[i] = time.Time{} // unless this ends the step
	usenet := rel.Protocol == core.ProtocolUsenet
	if !usenet {
		rel.InfoHash = rel.TorrentInfoHash()
	}
	if r.Search != nil {
		chosen := *r.Search
		chosen.Name, chosen.Size = rel.Name, rel.Size
		if i != 0 && chosen.Why == keep.ChoseBest {
			chosen.Why = keep.ChoseNext
		}
		r.Search = &chosen
	}
	if d, ok := w.offers[rel.InfoHash]; ok && !usenet && all[i].state == there {
		if r.Search != nil {
			r.Search.Why = keep.ChoseHeld
		}
		return p.take(d, rel, r), false
	}
	refusal := keep.Attempt{ReleaseID: rel.ID, Outcome: "refused", Content: rel.InfoHash}
	if i != 0 {
		r.ResumeRelease = Resume{Version: 1, Source: rel.IndexerID, Release: rel.ID, Content: rel.TorrentInfoHash(), Waits: waitsOf(r.ResumeRelease)}.encode()
	}
	if usenet {
		delete(w.learned, i)
		if r, on = p.tryNZB(long, j, t, rel, r, w, all[i].state == unproven); on {
			delete(w.stored, i) // it is not, or cannot be used now
		}
		return r, on
	}
	r.Verdict, r.FoundContent = runner.AddsOff, rel.InfoHash
	pass := func(until time.Time, why error) {
		if w.passed == nil {
			w.passed, w.why = &rel, why
		}
		w.learned[i], w.again = until, sooner(w.again, until)
	}
	var of []accountStand // what each account is for the release (stand.go)
	valid := keep.ValidRelease(rel.InfoHash, rel.Size)
	if valid {
		_, c, err := p.known(ctx, rel.InfoHash, rel.ID)
		if err != nil {
			return runner.Result{Err: err}, false
		}
		valid = !c.Dead // else it could never be bound
	}
	if !valid {
		// Its own fields cannot be recorded on a dispatch (a negative
		// size), or it is dead: refused on every account before any is asked.
		of = []accountStand{{is: refusesIt}}
	} else {
		for _, a := range p.accounts {
			if !p.repairs || a.Fingerprint == p.repair.Account {
				of = append(of, p.stand(j, a, rel.ID, rel.InfoHash, rel.Size, w, now))
			}
		}
	}
	if on := w.open[rel.InfoHash]; len(on) > 0 {
		// Another title's add of it is on its way, or nobody knows yet whether it
		// is. It goes to no other account before that is settled, and the title
		// waits for that. Of an account that cannot be read nobody learns it: then
		// another release goes, unless the job has only this one.
		if j.Reason != keep.ReasonPicked && j.Kind != keep.JobSeason && !p.repairs && !slices.ContainsFunc(p.accounts, func(a debrid.KeepInventory) bool {
			if j.OthersUntil.After(now) { // it waits already, and as long as nobody says that the add is over
				return a.Fingerprint == "" || slices.Contains(on, a.Fingerprint)
			}
			return !a.Left && slices.Contains(on, a.Fingerprint)
		}) {
			if j.TriesLeft(0) {
				at := now.Add(time.Hour)
				w.ends = sooner(w.ends, at)
				pass(at, keep.ErrDispatchOpen)
			}
			return r, true
		}
		if p.seesOthers() {
			note(&r, keep.Attempt{ReleaseID: rel.ID, Outcome: "pending", Content: rel.InfoHash})
			r.Verdict, r.Err, r.Found, r.Others = runner.Downloading, nil, "", true
			return r, false
		}
		r.Verdict, r.Err, r.Found = runner.Retry, keep.ErrDispatchOpen, rel.ID
		return r, false
	}
	w.said = true
	defer func() { w.heard(of) }()
	for {
		i := whoseTurn(of, !j.WaitsForOthers().IsZero(), p.waitsSince())
		if i < 0 {
			break
		}
		at := &of[i]
		a := at.a
		if at.is != isFree {
			w.paces = nzbs
			return p.waitForTurn(r, w, rel, of, i), false
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < core.DebridProviderTimeout {
			w.said = false // no account was asked
			r.Verdict, r.Err, r.Found = runner.Retry, context.DeadlineExceeded, rel.ID
			return r, false
		}
		if a.Cached != nil {
			got, is, err := p.serve(w.asking, j, t, *at, rel, d.candidates, now)
			switch {
			case got != nil:
				p.boundAs(got, rel, j.Reason == keep.ReasonPicked)
				return p.take(*got, rel, r), false
			case err != nil:
				w.said = false
				r.Verdict, r.Err, r.Found = runner.Retry, err, rel.ID
				return r, false
			case p.wrong[rel.InfoHash]:
				return r, true // its file is not for the title, wherever it is
			}
			w.cut = w.cut || is.is == isPaused
			*at = is
			continue
		}
		receipt, row, err := p.send(ctx, j, t, a, rel, r.Search, hashes(d.candidates))
		// A sibling in this walk must see the new item and choose its own file.
		if receipt.Sent || receipt.Outcome == debrid.KeepReused || receipt.Outcome == debrid.KeepPending {
			p.changed(a.Fingerprint, rel.InfoHash)
		}
		// The release stays found when the add failed and the receipt says
		// it is on no account; settlement drops it if spent (keep.Spent).
		r.Verdict, r.Err, r.Found = runner.Retry, err, ""
		if err != nil && (!receipt.Sent || receipt.Outcome == debrid.KeepRejected || receipt.Outcome == debrid.KeepFailed) {
			r.Found = rel.ID
		}
		// The title waits for this account alone: no NZB, no other version and no other account
		// may have something for it now.
		alone := func(need string) string {
			if r.Goes || slices.ContainsFunc(of, func(s accountStand) bool { return s.is == isFree && s.a.Fingerprint != a.Fingerprint }) {
				return ""
			}
			return need
		}
		waits := !receipt.Sent && receipt.Outcome != debrid.KeepPending && waitsFor(err)
		if row.ID != "" {
			w.said = false
			r.Goes = nzbs || len(p.others) > 0 // whatever becomes of it, the next step has that
			if waits {
				p.nameWait(&r, a, alone(needOf(err)), t.Released)
			}
			r.Search = nil // recorded with the add's start
			r.Attempts = slices.DeleteFunc(r.Attempts, refusal.Same)
			p.noteMet(&r, rel, of)
			p.answer(ctx, j, t, a, rel, row, receipt, now, &r)
			if receipt.Sent && receipt.Outcome == debrid.KeepRejected && errors.Is(err, core.ErrDownloadLimit) {
				// Every job knows it once this is settled, and then goes on to
				// the next account (runner.Continuation).
				until := now.Add(activeFullFor)
				if errors.Is(err, core.ErrStoredLimit) {
					until = now.Add(fullFor)
				}
				if at := core.SourceRetryAt(err); at.After(until) {
					until = at
				}
				r.Settle.FullUntil = until
				w.rooms = w.rooms.with(p.takers(), a.CredentialFP, until)
				r.NoRoom = w.rooms.none
				need := ""
				if !r.NoRoom.IsZero() {
					need = alone(keep.NeedAdd)
				}
				p.nameFull(&r, w, need)
			} else if receipt.Sent && (receipt.Outcome == debrid.KeepRejected || receipt.Outcome == debrid.KeepFailed) {
				if len(w.rooms.full) > 0 { // the wait for that one goes on
					p.nameFull(&r, w, "")
				}
				p.saidNo(r.Settle, a, err, receipt.Outcome == debrid.KeepRejected && debrid.KeepHeld(err))
			}
			if r.Settle != nil && r.Settle.Receipt.Outcome == keep.ReceiptUnsent && errors.Is(err, core.ErrDebridAuth) {
				r.Verdict = runner.AccountUnreadable
			}
			return r, false
		}
		// No row: nothing was sent (Authorize precedes a send), and what the account
		// said is what it is for the release now.
		is, over := p.unsent(ctx, j, *at, rel, receipt, err, now)
		if receipt.Outcome == debrid.KeepPending || is.is == holdsIt {
			w.met = append(w.met, rel.InfoHash)
		}
		if over {
			// An item already on the account and downloading is followed, never read
			// as a refusal, whatever its error wraps.
			switch {
			case errors.Is(err, keep.ErrSendsSpent) || receipt.Outcome != debrid.KeepPending && debrid.KeepPreSendOf(err) == debrid.KeepPreSendSpent:
				r.Verdict, r.Err, r.Found = runner.Exhausted, nil, ""
			case receipt.Outcome == debrid.KeepPending:
				r.Verdict, r.Found = runner.Downloading, ""
				w.said = false
			default:
				w.said = false
			}
			p.noteMet(&r, rel, of)
			return r, false
		}
		*at = is
	}
	p.noteMet(&r, rel, of)
	r.Verdict, r.Err, r.Found = runner.AddsOff, nil, ""
	picked := j.Reason == keep.ReasonPicked
	q := asker{picked: picked, season: j.Kind == keep.JobSeason, others: j.WaitsForOthers(), unread: nzbs && p.readLong(), room: w.rooms.soon, now: now}
	v := decide(tallied(of), q)
	if onlyServed(of) {
		w.uncached[i] = true
	}
	unreadAccounts := func() (err error) {
		for _, s := range of {
			if s.is == isUnread {
				err = errors.Join(err, s.why)
			}
		}
		return err
	}
	if k := slices.IndexFunc(of, func(s accountStand) bool { return s.is == isPaused }); k >= 0 && w.paused == nil {
		w.paused = &of[k]
	}
	switch v.fate {
	case goesOn:
		if v.unread {
			w.left, w.waits = unreadAccounts(), true
		}
		if v.until.IsZero() {
			w.no[i] = !v.room && !v.unread
			return r, true
		}
		until := v.until
		if v.by == keptOut && !tallied(of).answered() && !v.room {
			until = until.Add(time.Duration(p.jitter() * float64(5*time.Minute)))
		}
		if w.put != "" && rel.InfoHash == w.put && v.by == keptOut {
			w.learned[i] = until // the title does not wait for the one that it has lost there
			return r, true
		}
		pass(until, whyLater(v, of))
		return r, true
	case nothing:
		w.no[i] = true
		return r, true
	case waitsRoom:
		return p.waitForRoom(j, r, w, &rel, v.until), false // a pick never moves to another release
	case waitsPause:
		// The time is the earliest at which any release may go on, whoever it comes from. The
		// account is named whose time that is, or else the first that is paused.
		k := slices.IndexFunc(of, func(s accountStand) bool { return s.is == isPaused && s.until.Equal(v.until) })
		alone := k >= 0 && v.by == isPaused
		if k < 0 {
			k = slices.IndexFunc(of, func(s accountStand) bool { return s.is == isPaused })
		}
		w.paces = nzbs
		r, until, why := p.waitForTurn(r, w, rel, of, k), v.until, whyLater(v, of)
		if !w.again.IsZero() && w.again.Before(until) {
			until, why, alone = w.again, core.ErrDownloadPaused, false
		}
		if r.Err = (&core.SourceCooldownError{Until: until, Cause: why}); !alone {
			r.WaitNeed = "" // another release or account may have its turn first
		}
		return r, false
	case waitsRead:
		w.left = unreadAccounts()
		return unread(w.left), false
	case rests:
		// The season goes on with its next release.
		note(&r, keep.HeldNote(rel.ID, rel.InfoHash, v.until))
		r.Verdict = runner.Exhausted
	case passedOver:
		note(&r, keep.HeldNote(rel.ID, rel.InfoHash, v.until))
		if picked {
			held = v.until
			return stopHeld(), false // a pick never moves to another release
		}
		r.Verdict, r.Found = runner.Refused, rel.ID
		if !noted(j, r, now) {
			// The history has no room for it, and what it does not say would
			// be asked for again on the way back: the job itself waits.
			r.Verdict, r.Err = runner.Retry, &core.SourceCooldownError{Until: v.until, Cause: errPassedOver}
		}
	case isSpent:
		note(&r, refusal)
		w.no[i] = true
		r.Verdict, r.Found = runner.Refused, rel.ID
		return r, !picked && !noted(j, r, now)
	case waitsTrial:
		r.Verdict, r.SelectionStop, r.StopUntil = runner.Unverified, keep.StopTrial, now.Add(6*time.Hour)
	case pickFails:
		p.wentPast(j)
		r.Verdict = runner.Exhausted
	}
	return r, false
}

// unsent is what the account at is for the release after it was asked and nothing was
// sent. Whatever an account says, or does not say, is about itself, and the others have
// their turn. over ends the step: this server stops or its database fails, it refused
// the add itself, the job may send no more, or something is there or on its way
// (debrid.KeepPreSendAbort, KeepPreSendSpent).
func (p *pass) unsent(ctx context.Context, j keep.Job, at accountStand, rel core.Release, receipt debrid.KeepReceipt, err error, now time.Time) (is accountStand, over bool) {
	a, picked := at.a, j.Reason == keep.ReasonPicked
	as := func(is stand, until time.Time) (accountStand, bool) {
		return accountStand{a: a, is: is, until: until, why: err}, false
	}
	named := func() time.Time { // when the account says that it may be asked again
		if until := core.SourceRetryAt(err); until.After(now) {
			return until
		}
		return now.Add(keep.HeldFor)
	}
	if ctx.Err() != nil || err == nil {
		return at, true
	}
	var excluded *keep.ExcludedError
	if errors.As(err, &excluded) { // it failed there since this step read what did
		switch {
		case excluded.Until.IsZero() && (!picked || j.SaidNo(rel.ID, rel.InfoHash, rel.Size, a.Fingerprint)):
			return as(saidNoToIt, now.Add(keep.ExcludedFor))
		case j.There(rel.ID, rel.InfoHash, a.Fingerprint).Equal(excluded.Until):
			return as(hasIt, excluded.Until)
		}
		return as(keptOut, excluded.Until)
	}
	if receipt.Outcome == debrid.KeepPending {
		if x, out := p.excluded[keep.OpenContent{ContentKey: rel.InfoHash, AccountFP: a.Fingerprint}]; out && !x.SendOnly() {
			return p.unfinished(a, x, picked, now), false // the lists did not show it
		}
		return at, true
	}
	if errors.Is(err, keep.ErrSendsSpent) {
		return at, true
	}
	class := debrid.KeepPreSendOf(err)
	switch class {
	case debrid.KeepPreSendAbort, debrid.KeepPreSendSpent:
		if debrid.KeepAccountWait(err) { // beside another cause
			return as(isPaused, named())
		}
		return at, true
	case debrid.KeepPreSendWait:
		return as(isPaused, named())
	case debrid.KeepPreSendHeld:
		return as(holdsIt, named())
	case debrid.KeepPreSendRefused:
		return as(refusesIt, time.Time{})
	case debrid.KeepPreSendUnread:
		return as(isUnread, time.Time{})
	case debrid.KeepPreSendOff:
		if a.NoAdds {
			return as(neverTakes, time.Time{})
		} else if debrid.KeepTrialStays(err) {
			return as(trialStays, time.Time{})
		}
		return as(takesNone, time.Time{})
	}
	if class == debrid.KeepPreSendUnnamed {
		noteUnnamed(a.Kind, err)
	}
	var waited time.Duration
	if !j.WaitingSince.IsZero() {
		waited = now.Sub(j.WaitingSince)
	}
	later := keep.Backoff(waited, p.jitter())
	until := core.SourceRetryAt(err)
	if !until.After(now) {
		return as(isPaused, now.Add(later))
	}
	for _, s := range p.stood[needOf(err)] { // the line goes by this, and it can be longer than what one add is told
		if s.a.Fingerprint == a.Fingerprint && s.until.After(until) {
			until = s.until
		}
	}
	// An allowance can be used up for hours and name one minute at a time.
	if at := now.Add(min(max(later, time.Minute), 10*time.Minute)); at.After(until) {
		if last := p.waitsSince().Add(waitedFor); last.After(until) && at.After(last) {
			at = last // it is looked at once more before another one is asked
		}
		until = at
	}
	return as(isPaused, until)
}

// unnamedErrors are the errors that noteUnnamed has logged, up to unnamedMost.
var unnamedErrors struct {
	sync.Mutex
	seen map[string]bool
}

const unnamedMost = 64

// noteUnnamed logs once an answer to an add before its send that nothing knows
// (debrid.KeepPreSendUnnamed), for it belongs into the table there.
func noteUnnamed(kind string, err error) {
	unnamedErrors.Lock()
	defer unnamedErrors.Unlock()
	key := kind + " " + err.Error()
	if unnamedErrors.seen[key] || len(unnamedErrors.seen) >= unnamedMost {
		return
	}
	if unnamedErrors.seen == nil {
		unnamedErrors.seen = map[string]bool{}
	}
	unnamedErrors.seen[key] = true
	slog.Warn("keep: an account gave an unknown answer before an add, and is asked again later", "provider", kind, "error", err)
}

// waitForTurn has the whole job wait for the account of whose turn it is (whoseTurn).
func (p *pass) waitForTurn(r runner.Result, w *walk, rel core.Release, of []accountStand, i int) runner.Result {
	r.Verdict, r.Found = runner.Retry, rel.ID
	p.noteMet(&r, rel, of)
	at, need := of[i], keep.NeedAdd
	if r.Err = at.why; at.is != isPaused {
		r.Err = &core.SourceCooldownError{Until: at.until, Cause: core.ErrDownloadLimit}
	} else {
		need = at.need()
	}
	p.nameWait(&r, at.a, need, w.released)
	return r
}

// noteMet notes what a pick has met on its accounts now (unfinished).
func (p *pass) noteMet(r *runner.Result, rel core.Release, of []accountStand) {
	for _, s := range of {
		if s.met != "" {
			note(r, keep.Attempt{ReleaseID: rel.ID, Outcome: s.met, Content: rel.InfoHash, Account: s.a.Fingerprint})
		}
	}
}

// whyLater is the reason for the time of v.
func whyLater(v ruling, of []accountStand) error {
	switch v.by {
	case isFull, roomSoon:
		return core.ErrDownloadLimit
	case stoppedIt:
		return keep.ErrDispatchOpen
	case isPaused:
		for _, s := range of {
			if s.is == isPaused && s.until.Equal(v.until) {
				return s.why
			}
		}
		return core.ErrDownloadPaused
	case notCached:
		return debrid.ErrListIncomplete
	}
	return &keep.ExcludedError{Until: v.until}
}

// saidNo has the settlement of an add write down what its account said no to it, where
// that is about the account alone. What becomes of the release then the next step
// decides, by what each account is for it (try). With no other that takes adds it is
// spent, as it is by what is about its content.
func (p *pass) saidNo(s *keep.Settlement, a debrid.KeepInventory, err error, there bool) {
	others := !p.repairs && slices.ContainsFunc(p.accounts, func(o debrid.KeepInventory) bool { return o.Fingerprint != a.Fingerprint && !o.NoAdds })
	switch no := saidNo(err); {
	case others && there:
		s.No = keep.NoThere
	case others:
		s.No = no
	case there:
		s.Held = true
	case no == keep.NoTooLarge && p.job.Reason != keep.ReasonPicked && p.job.Kind != keep.JobSeason:
		s.No = no // a smaller one may do
	}
}

// waitsOf are the torrents a record waits for (Resume.Waits).
func waitsOf(record string) string {
	var r Resume
	_ = json.Unmarshal([]byte(record), &r)
	return r.Waits
}

// waitFor ends a step in which the job waits for the NZB rel until then.
func (p *pass) waitFor(r runner.Result, rel *core.Release, until time.Time) runner.Result {
	r.Verdict, r.Found, r.FoundContent, r.ResumeRelease = runner.Retry, rel.ID, "", keep.OnlyWaits(r.ResumeRelease)
	r.Err = &core.SourceCooldownError{Until: until, Cause: core.ErrSourceUnavailable}
	return r
}

// note puts a among what a step says, in place of what that says of the same
// release and account.
func note(r *runner.Result, a keep.Attempt) {
	r.Attempts = append(slices.DeleteFunc(r.Attempts, a.Same), a)
}

// noted reports whether j's history takes what r says of the release found.
func noted(j keep.Job, r runner.Result, now time.Time) bool {
	after := keep.NoteAttempts(j, r.Attempts, now).Attempts
	return keep.Spent(after, r.Found, r.FoundContent) || !keep.HeldUntil(after, r.Found, r.FoundContent, now).IsZero()
}

// sooner is the earlier of two times; a zero one is none.
func sooner(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// ownAdd decides this job's own followed add o from its own item, before
// any cached decision or search: a finished item is read by its id on the
// account the add went to, listed or not, and its files are judged against
// the title and the release and target the add recorded. Files adoption can
// bind give the decision Run adopts through o. Files it never can (unusable),
// or content whose record is dead, end the add: closed as failed, charged,
// its release spent, the item left on the account, as an answer with such
// files does (the removal gate keeps a failed trial). Anything else is not
// decided here (false): the item is not finished or not readable now, the
// add is not charged or names no item, or it is not the job's pick;
// reconciliation follows it. A search can neither hide the item nor put
// another release in its place.
//
// exact: the job has one release, which its record names (a pick, or a
// season's). A season's job says of an item without a file for its title that
// this is about the title alone.
func (p *pass) ownAdd(ctx context.Context, j keep.Job, o keep.Dispatch, prior Resume, exact bool, now time.Time) (decision, bool) {
	if o.JobID != j.ID || !o.Followed() || !o.Charged || o.ItemID == "" || p.Claim == nil || exact && !prior.dispatched(o) {
		return decision{}, false
	}
	rel, ok := sentRelease(o)
	if !ok {
		return decision{}, false
	}
	if exact {
		rel.IndexerID, rel.Private = prior.Source, o.Private || prior.Private
	}
	t, _ := p.title(ctx, j.TitleKey)
	if t == nil || t.IsFutureRelease(now) {
		return decision{}, false // Run reports it
	}
	a, files, ok := p.ownFiles(ctx, o, rel, now)
	if !ok {
		return decision{}, false
	}
	d := decision{uncached: true}
	dead := false
	why, took, err := p.takeItem(ctx, &d, t, rel, a, o.ItemID, files, now)
	if err != nil {
		return decision{uncached: true, result: runner.Result{Err: err, Coverage: j.Coverage}}, true
	}
	season := j.Kind == keep.JobSeason || p.repairs
	barred := p.mayTake(rel) == keep.FilledSkipped // as when it is bound (publicationCheck)
	refused := p.refuses(t, rel)                   // since it was sent
	if barred || refused {
		d, took = decision{uncached: true}, false
	}
	if took {
		d.binding.Story = chosenBy(d.binding.Story, rel.Target)
		err := p.describe(ctx, &d, rel, files, now)
		if dead = errors.Is(err, vault.ErrDead); err != nil && !dead {
			return decision{}, false
		}
		if dead {
			d = decision{uncached: true}
		}
	}
	if len(d.routes) != 0 {
		p.boundAs(&d, rel, exact && j.Kind != keep.JobSeason)
		d.result = runner.Result{Verdict: runner.Matched, Coverage: j.Coverage, PickPrivate: exact && rel.Private,
			Attempts: []keep.Attempt{{ReleaseID: rel.ID, Outcome: "matched", Content: o.ContentKey}}}
		return d, true
	}
	if !dead && why == "" && !barred && !refused && !unusable(t, rel, files, p.marked, p.picked) {
		return decision{}, false
	}
	d.result = p.failOwn(ctx, j, o)
	if in := d.result.Settle; in != nil && !dead {
		if barred || why == keep.AttemptUnfit || p.up != nil && why != "" || refused && (season || p.up != nil) { // of this title, not of the release
			in.Unusable = keep.AttemptUnfit
		} else if refused {
			in.Unusable = "refused"
		} else if season {
			in.Unusable = keep.AttemptNoFile
		}
	}
	return d, true
}

// sentRelease is the release that the add o is of; false if its target cannot be read.
func sentRelease(o keep.Dispatch) (core.Release, bool) {
	rel := core.Release{Protocol: core.ProtocolTorrent, ID: o.ReleaseID, Name: o.ReleaseName, Size: o.ReleaseSize, InfoHash: o.ContentKey, Private: o.Private}
	return rel, o.Target == "" || json.Unmarshal([]byte(o.Target), &rel.Target) == nil
}

// ownFiles reads the files of the finished item of j's own add o by its id; not
// ok when it is not finished or cannot be read now.
func (p *pass) ownFiles(ctx context.Context, o keep.Dispatch, rel core.Release, now time.Time) (a debrid.KeepInventory, files []debrid.KeepFile, ok bool) {
	if p.load(ctx, now) != nil {
		return a, nil, false
	}
	i := slices.IndexFunc(p.accounts, func(a debrid.KeepInventory) bool {
		return a.ProviderID == o.ProviderID && a.Fingerprint == o.AccountFP && a.CredentialFP == o.CredentialFP
	})
	// A pass that read its accounts before the add was authorized cannot
	// settle it.
	if i < 0 || p.readAt.Before(o.AuthorizedAt) {
		return a, nil, false
	}
	a = p.accounts[i]
	ctx = debrid.WithKeepRequests(ctx, 4) // an item's state, and its files in two
	budget := probes{prefix: sha256.New()}
	for _, it := range a.Items[o.ContentKey] {
		if it.ID == o.ItemID {
			if state, err := p.itemState(ctx, a, o.ContentKey, it, &budget); err != nil || budget.exhausted || state != debrid.ObservedFinished {
				return a, nil, false
			}
		}
	}
	// The detail read answers only for this item, with this content,
	// finished.
	budget.candidate(rel, nil)
	files, err := p.files(ctx, a, o.ContentKey, o.ItemID, &budget)
	return a, files, err == nil && !budget.exhausted && current(p.accounts)
}

// failOwn ends j's own add o, whose finished item is of no use to its title.
func (p *pass) failOwn(ctx context.Context, j keep.Job, o keep.Dispatch) runner.Result {
	c, found, err := p.Claim(ctx, o.ClaimID, o.InstallID, o.ProviderID, o.CredentialFP, o.ContentKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	in := &keep.Settlement{DispatchID: o.ID, Reading: keep.Reading{State: keep.ReadAdoption, At: p.readAt, Item: keep.ItemUnusable, ItemID: o.ItemID}}
	if found {
		in.Claim = claimEvidence(c)
	}
	return runner.Result{Settle: in, Coverage: j.Coverage}
}

// chosenBy is the story of a file that KeepChoose took for a release with this
// target: the target's number, which the file has also when the episode got
// another one since (keep.Binding.Story).
func chosenBy(s keep.Story, c *core.ReleaseTarget) keep.Story {
	if c == nil || c.Episode <= 0 || s.Episode <= 0 {
		return s
	}
	if s.Season, s.Episode, s.Absolute = c.Season, c.Episode, c.AbsoluteEpisode; c.CanonicalEpisode > 0 {
		s.Season, s.Episode = c.CanonicalSeason, c.CanonicalEpisode
	}
	return s
}

// elsewhere is the step of a job whose title's key is another episode's now, or
// nobody's: it waits, and binds nothing. An own add whose item has finished
// would wait with it for as long, and keep the owner's Search away (ErrBusy).
// It ends keep.StopLimit after its send. The item stays on the account, where
// the title finds it again by its content.
func (p *pass) elsewhere(ctx context.Context, j keep.Job) runner.Result {
	waits := runner.Result{Verdict: runner.Renumbered}
	if p.Claim == nil {
		return waits
	}
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return runner.Result{Err: err}
	}
	for _, o := range open {
		if o.Unreadable || o.JobID != j.ID || !o.Followed() || !o.Charged || o.ItemID == "" || now.Before(o.AuthorizedAt.Add(keep.StopLimit)) {
			continue
		}
		rel := core.Release{Protocol: core.ProtocolTorrent, ID: o.ReleaseID, InfoHash: o.ContentKey}
		if _, _, ok := p.ownFiles(ctx, o, rel, now); ok {
			r := p.failOwn(ctx, j, o)
			if r.Settle != nil && (j.Kind == keep.JobSeason || p.repairs || p.up != nil) {
				r.Settle.Unusable = keep.AttemptUnfit
			}
			return r
		}
	}
	return waits
}

// downloads reports whether the server starts downloads now.
func (p *pass) downloads() bool { return p.Download != nil && p.Download() }

func (p *pass) send(ctx context.Context, j keep.Job, t *core.Title, a debrid.KeepInventory, rel core.Release, search *keep.HistorySearch, also []string) (debrid.KeepReceipt, keep.Dispatch, error) {
	ctx, cancel := context.WithTimeout(ctx, core.DebridProviderTimeout)
	defer cancel()
	var row keep.Dispatch
	private := rel.Private || core.PrivateHashSeen(rel.InfoHash)
	content := func(ctx context.Context) (debrid.KeepContent, error) {
		if p.unlisted[keep.OpenContent{ContentKey: rel.InfoHash, AccountFP: a.Fingerprint}] {
			return debrid.KeepContent{}, debrid.ErrFilesIncomplete
		}
		_, c, err := p.known(ctx, rel.InfoHash, rel.ID)
		if err != nil {
			err = fmt.Errorf("%w: %w", debrid.ErrKeepRecord, err)
		}
		return c, err
	}
	purpose := debrid.KeepPurposeNew
	if p.repairs {
		purpose = debrid.KeepPurposeRestore
	}
	q := debrid.KeepAdd{Purpose: purpose, Release: rel, Title: t, Also: also, Download: !private && p.downloads(), AllowDownload: p.downloads, Content: content, Sends: j.Adds}
	var err error
	if q.Unattended, err = p.Store.Unattended(ctx, j); err != nil { // a person can have come to it since the step began
		return debrid.KeepReceipt{}, row, err
	}
	q.Authorize = func(ctx context.Context, req debrid.KeepDispatch) error {
		if !req.CachedOnly && !p.downloads() {
			return keep.ErrStale
		}
		if req.CredentialFP != a.CredentialFP || !current(p.accounts) {
			return keep.ErrStale
		}
		if ok, err := p.better(t, rel, debrid.File{}); err != nil || !ok {
			return cmp.Or(err, keep.ErrStale)
		}
		if p.refuses(t, rel) || !p.mayCome(t, rel) {
			return keep.ErrStale // blocked since it was found, or the sources are others now
		}
		var target string
		if rel.Target != nil {
			b, err := json.Marshal(rel.Target)
			if err != nil {
				return err
			}
			target = string(b)
		}
		var err error
		row, err = p.Store.BeginDispatch(ctx, keep.Dispatch{
			ProviderID: a.ProviderID, ProviderKind: a.Kind, AccountFP: a.Fingerprint, CredentialFP: req.CredentialFP,
			ContentKey: req.InfoHash, ReleaseID: rel.ID, ReleaseName: rel.Name, ReleaseSize: rel.Size, Private: private || req.Private, Target: target,
			Purpose: req.Purpose, CachedOnly: req.CachedOnly, ClaimID: req.ClaimID, InstallID: p.InstallID,
			JobID: j.ID, KeepID: j.KeepID, TitleKey: j.TitleKey, Node: j.OwnerNode,
			Search: search,
		})
		return err
	}
	q.Picked = p.picked
	q.AuthorizeSelect = func(ctx context.Context, sel debrid.KeepSelection) error {
		return p.bindSelection(ctx, j, t, rel, row.ID, sel)
	}
	receipt, err := p.Add(ctx, a.ProviderID, q)
	return receipt, row, err
}

func (p *pass) bindSelection(ctx context.Context, j keep.Job, t *core.Title, rel core.Release, id string, sel debrid.KeepSelection) error {
	// A renewal may have advanced the revision since the step started.
	live, err := p.Store.Job(ctx, j.ID)
	if err != nil {
		return err
	}
	if live.OwnerNode != j.OwnerNode || !current(p.accounts) || p.mayTake(rel) == keep.FilledSkipped || p.refuses(t, rel) {
		return keep.ErrStale
	}
	if err = p.Store.CheckLease(ctx, live); err != nil {
		return err
	}
	_, err = p.Store.BindJobSelection(ctx, j.Kind, id, sel.ItemID, sel.FileIDs)
	return err
}

// resume finishes the file selection of the add d. For a picked job (Run
// checked d with Resume.dispatched), and for a season's, the release carries the
// record's target and its sticky private flag.
func (p *pass) resume(ctx context.Context, j keep.Job, d keep.Dispatch, as core.KeepAsker) runner.Result {
	r := runner.Result{Coverage: j.Coverage}
	// ended closes the add as failed, as it would have at its answer.
	ended := func() runner.Result {
		at, err := p.Store.DatabaseTime(ctx)
		if err != nil {
			return runner.Result{Err: err}
		}
		r.Err, r.Settle = nil, &keep.Settlement{DispatchID: d.ID, Reading: keep.Reading{State: keep.ReadAdoption, At: at, Item: keep.ItemUnusable, ItemID: d.ItemID}}
		return r
	}
	season := j.Kind == keep.JobSeason || p.repairs
	// unfit closes it so for a rule of the title, which says nothing of the
	// release to a season, or to the other titles of a torrent that is put back.
	unfit := func() runner.Result {
		if r = ended(); (season || p.up != nil) && r.Settle != nil {
			r.Settle.Unusable = keep.AttemptUnfit
		}
		return r
	}
	rel := core.Release{Protocol: core.ProtocolTorrent, ID: d.ReleaseID, Name: d.ReleaseName, Size: d.ReleaseSize, InfoHash: d.ContentKey, Private: d.Private}
	if p.mayTake(rel) == keep.FilledSkipped {
		if r = unfit(); r.Settle != nil {
			r.Settle.Unusable = keep.AttemptUnfit // of this title alone, whatever the job
		}
		return r
	}
	stop := func(reason string) runner.Result {
		at, err := p.Store.DatabaseTime(ctx)
		if err != nil {
			return runner.Result{Err: err}
		}
		slog.Warn("keep: selection stopped", "dispatch", d.ID, "reason", reason)
		until, failed := d.Stopped(reason, debrid.KeepStopUntil(r.Err, at), !p.downloads(), at)
		if failed {
			if r = ended(); r.Settle != nil {
				r.Settle.SelectionStop = reason
			}
			return r
		}
		r.SelectionStop, r.StopUntil = reason, until
		if !runner.IsPermanent(r.Err) {
			r.Verdict = runner.Unverified
		}
		return r
	}
	switch {
	case d.InstallID != p.InstallID:
		return stop(keep.StopInstallation)
	case d.ProviderKind != config.DebridRealDebrid:
		return stop(keep.StopProvider)
	case d.SelectCount >= keep.MaxSelections:
		return stop(keep.StopSelectionsSpent)
	}
	var pick Resume
	if (season || j.Reason == keep.ReasonPicked) && json.Unmarshal([]byte(j.ResumeRelease), &pick) == nil {
		rel.Private = rel.Private || pick.Private
		rel.Target = pick.target()
	} else if d.Target != "" {
		if err := json.Unmarshal([]byte(d.Target), &rel.Target); err != nil || rel.Target == nil {
			r.Err = runner.Permanent(errors.New("keep: invalid stored file target"))
			return stop(keep.StopTarget)
		}
	}
	t, untitled := p.title(ctx, j.TitleKey)
	if t == nil {
		return untitled
	}
	if p.refuses(t, rel) { // since it was sent
		if r = unfit(); r.Settle != nil {
			r.Settle.Unusable = cmp.Or(r.Settle.Unusable, "refused")
		}
		return r
	}
	content := func(ctx context.Context) (debrid.KeepContent, error) {
		_, c, err := p.known(ctx, d.ContentKey, d.ReleaseID)
		return c, err
	}
	if c, err := content(ctx); err != nil {
		return runner.Result{Err: err}
	} else if c.Dead {
		return ended() // whatever its account says
	}
	// The profile may have changed since the release was ranked.
	file := pick.FileSize
	if d.ContentKey == p.lost.Content {
		file = p.lost.FileSize
	}
	if ok, err := p.withinLimits(t, as, rel, file); err != nil {
		return runner.Result{Err: err}
	} else if !ok {
		return unfit()
	}
	if ok, err := p.better(t, rel, debrid.File{}); err != nil {
		return runner.Result{Err: err}
	} else if !ok {
		return unfit()
	}
	var sent bool
	r.Err = p.ResumeSelection(ctx, d.ProviderID, debrid.KeepResume{Sent: &sent,
		Restore: d.Purpose == debrid.KeepPurposeRestore,
		ClaimID: d.ClaimID, CredentialFP: d.CredentialFP, ItemID: d.ItemID, SelectCount: d.SelectCount, Release: rel, Title: t, Picked: p.picked,
		AllowDownload: p.Download, Content: content,
		AuthorizeSelect: func(ctx context.Context, sel debrid.KeepSelection) error {
			err := p.bindSelection(ctx, j, t, rel, d.ID, sel)
			if err == nil {
				d.SelectCount++
			}
			return err
		},
	})
	if sent && p.loaded {
		p.changed(d.AccountFP, d.ContentKey)
	}
	if debrid.KeepContentRefused(r.Err) { // the item holds other or dead content
		missing := season && debrid.KeepFileMissing(r.Err)
		if r = ended(); missing && r.Settle != nil {
			r.Settle.Unusable = keep.AttemptNoFile
		}
		return r
	}
	if reason := debrid.KeepSelectionStop(r.Err, sent); reason != "" {
		return stop(reason)
	}
	if r.Err == nil {
		r.Verdict = runner.Downloading
	} else {
		if sent {
			r.Settle = &keep.Settlement{DispatchID: d.ID, RetryAt: core.SourceRetryAt(r.Err)}
		}
		if errors.Is(r.Err, debrid.ErrTransport) && (j.Outcome != keep.JobWaiting || j.WaitingSince.IsZero()) {
			slog.Warn("keep: retrying selection", "dispatch", d.ID, "reason", "provider transport failure")
		}
	}
	return r
}

func (p *pass) answer(ctx context.Context, j keep.Job, t *core.Title, a debrid.KeepInventory, rel core.Release, row keep.Dispatch, rc debrid.KeepReceipt, now time.Time, r *runner.Result) {
	in := &keep.Settlement{
		DispatchID: row.ID,
		Receipt: keep.Receipt{
			Outcome: keep.ReceiptOutcome(rc.Outcome), ItemID: rc.ItemID, QueueID: rc.QueueID,
			ClaimID: rc.ClaimID, Origin: keep.ClaimOrigin(rc.Origin), Proof: keep.ClaimProof(rc.Proof),
			Listed: rc.ItemFailed,
		},
		ByID: debrid.KeepAsksOne(a.Kind, rc.ItemID, rc.QueueID),
	}
	in.CachedOnly = !p.downloads()
	if (j.Kind == keep.JobSeason || p.repairs) && rc.Outcome == debrid.KeepFailed && debrid.KeepFileMissing(r.Err) {
		in.Unusable = keep.AttemptNoFile
	}
	r.Settle = in
	defer func() { in.RetryAt = core.SourceRetryAt(r.Err) }()
	// An add whose login is refused is no add: the account cannot be used, and
	// nothing is said of the release.
	if !rc.Sent || rc.Outcome == debrid.KeepRejected && errors.Is(r.Err, core.ErrDebridAuth) {
		in.Receipt = keep.Receipt{Outcome: keep.ReceiptUnsent}
		return
	}
	// The file request failed but the provider still has our item.
	if rc.SelectionStop != "" {
		in.Receipt.Outcome, in.SelectionStop, in.StopUntil = keep.ReceiptPending, rc.SelectionStop, rc.StopUntil
		return
	}
	switch rc.Outcome {
	case debrid.KeepUncertain:
		at, err := p.Store.DatabaseTime(ctx)
		if err != nil {
			r.Err, r.Settle = err, nil
			return
		}
		in.SentBy = at
	case debrid.KeepReady:
		if rc.ItemID == "" {
			return
		}
		ctx = core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
		files, err := a.Files(ctx, rel.InfoHash, rc.ItemID)
		if err == nil {
			files, err = p.asBound(ctx, rel.InfoHash, files)
		}
		var d decision
		why, took := "", false
		if err == nil {
			why, took, err = p.takeItem(ctx, &d, t, rel, a, rc.ItemID, files, now)
		}
		if !took || p.mayTake(rel) == keep.FilledSkipped {
			if err == nil && p.up != nil && why != "" {
				in.Unusable = keep.AttemptUnfit // proven: the add is over
			}
			r.Err = err
			return
		}
		if err = p.describe(ctx, &d, rel, files, now); err != nil {
			r.Err = err
			return
		}
		p.boundAs(&d, rel, j.Reason == keep.ReasonPicked)
		r.Release = vault.Hold(p.Vault, d.hold.VaultKey)
		if !p.verified(ctx, &d) {
			r.Err = keep.ErrStale
			return
		}
		if err = p.protect(ctx, j, a, d.routes[0], rel.InfoHash); err == nil {
			err = d.sealFor(ctx, row)
		}
		if err != nil {
			r.Err = err
			return
		}
		in.Publication = &keep.Publication{Hold: d.hold, Route: d.routes[0], Binding: d.binding, Check: p.publicationCheck(d)}
	}
}

// sealFor makes the stored record private when the add it is published
// through is (decision.seal).
func (d *decision) sealFor(ctx context.Context, o keep.Dispatch) error {
	if !o.Private || d.seal == nil {
		return nil
	}
	return d.seal(ctx, d)
}

func (p *pass) protect(ctx context.Context, j keep.Job, a debrid.KeepInventory, r keep.Route, hash string) error {
	if a.Current != nil && !a.Current() {
		return keep.ErrStale
	}
	return p.Store.ProtectAdoption(ctx, j, keep.ItemRef{InfoHash: hash, ItemID: r.ItemID, CredentialFP: a.CredentialFP}, p.RemovalStarted)
}

// adopt is what a verified match does about the job's own open add. The
// add's own item settles through the add, which then claims it. Any other
// finished copy, on whatever account, publishes as a match, and the add stays
// open for reconciliation: nil with the copies left in d.routes. An item that
// can be the add's own but cannot settle it now waits for reconciliation
// (keep.ErrTitleAddOpen): bound as a match, it would lose its origin. One
// whose claim was never written can be bound as a match all the same. Its
// origin is not restored: the item stays unowned, so Keep never removes it.
func (p *pass) adopt(ctx context.Context, j keep.Job, d *decision) (*keep.Settlement, error) {
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return nil, err
	}
	copies := d.routes
	for _, o := range open {
		if o.JobID != j.ID {
			continue
		}
		mine := func(r keep.Route) bool {
			return (o.AccountFP == "" || r.AccountFP == o.AccountFP) && (o.ContentKey == "" || o.ContentKey == d.hold.ContentKey) && (o.ItemID == "" || o.ItemID == r.ItemID)
		}
		i := slices.IndexFunc(d.routes, func(r keep.Route) bool { return mine(r) && r.ProviderID == o.ProviderID })
		if i >= 0 && !o.Unreadable && o.Followed() && o.Charged && o.ItemID != "" {
			return p.settleOwn(ctx, j, *d, o, d.routes[i])
		}
		copies = slices.DeleteFunc(slices.Clone(copies), mine)
	}
	if len(copies) == 0 {
		return nil, keep.ErrTitleAddOpen
	}
	d.routes = copies
	for _, r := range copies {
		a, err := p.account(r)
		if err != nil {
			return nil, err
		}
		if err := p.protect(ctx, j, a, r, d.hold.ContentKey); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// account is the inventory route r was read from.
func (p *pass) account(r keep.Route) (debrid.KeepInventory, error) {
	i := slices.IndexFunc(p.accounts, func(a debrid.KeepInventory) bool {
		return a.ProviderID == r.ProviderID && a.Fingerprint == r.AccountFP
	})
	if i < 0 {
		return debrid.KeepInventory{}, keep.ErrStale
	}
	return p.accounts[i], nil
}

// settleOwn settles the job's add o with its own finished item r.
func (p *pass) settleOwn(ctx context.Context, j keep.Job, d decision, o keep.Dispatch, r keep.Route) (*keep.Settlement, error) {
	a, err := p.account(r)
	if err != nil {
		return nil, err
	}
	if a.CredentialFP != o.CredentialFP || p.Claim == nil {
		return nil, keep.ErrStale
	}
	if err := p.protect(ctx, j, a, r, d.hold.ContentKey); err != nil {
		return nil, err
	}
	if err := d.sealFor(ctx, o); err != nil {
		return nil, err
	}
	c, found, err := p.Claim(ctx, o.ClaimID, o.InstallID, o.ProviderID, o.CredentialFP, o.ContentKey)
	if err != nil {
		return nil, err
	}
	in := &keep.Settlement{
		DispatchID:  o.ID,
		Reading:     keep.Reading{State: keep.ReadAdoption, At: p.readAt, Item: keep.ItemUsable, ItemID: r.ItemID},
		Publication: &keep.Publication{Hold: d.hold, Route: r, Binding: d.binding, Check: p.publicationCheck(d)},
	}
	if found {
		in.Claim = claimEvidence(c)
	}
	return in, nil
}

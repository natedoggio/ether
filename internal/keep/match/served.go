package match

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// An account without items (debrid.KeepInventory.Cached) has its turn in the walk as any other
// has, release by release and in the owner's order. Where another account gets an add it is
// asked whether its service has the release cached. A yes is a copy that is there: nothing is
// sent, and no try is used. A no is worth no more than the moment. Nothing of it all is noted
// at the job. A cached release that gives the title no copy is remembered by the account
// (debrid.KeepPast), so the next step goes on behind it.

// servedRequests is what one step may ask of the services without items, all of them
// together. The next step goes on where this one stopped: a question is for as many of the
// releases that a search found as the service takes, and the files of each are read once.
const servedRequests = 10

// servedAgain is when that step comes, however long the title has waited.
const servedAgain = 5 * time.Minute

// silentAgain is when a title is searched for again if there was a release that a service said
// nothing of, and none to be had. A no would leave it for its next ordinary search.
const silentAgain = time.Hour

// serve is the turn of the account at, which has no items, for rel. got is the copy that it has
// there, with those that others have by now. Without one, is says what the account is for the
// release; err ends the step. In the same question the service is asked for also, which may have
// their turn after rel.
func (p *pass) serve(ctx context.Context, j keep.Job, t *core.Title, at accountStand, rel core.Release, also []core.Release, now time.Time) (got *decision, is accountStand, err error) {
	a, hash := at.a, rel.InfoHash
	ends := func(said error) (*decision, accountStand, error) {
		switch {
		case errors.Is(said, debrid.ErrUnsupported):
			return nil, accountStand{a: a, is: takesNone, why: said}, nil
		case errors.Is(said, debrid.ErrKeepRequestsSpent) && ctx.Err() == nil:
			until := now.Add(servedAgain)
			return nil, accountStand{a: a, is: isPaused, until: until, why: &core.SourceCooldownError{Until: until, Cause: said}}, nil
		}
		is, over := p.unsent(ctx, j, at, rel, debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, said, now)
		if over {
			return nil, is, said
		}
		return nil, is, nil
	}
	no, look := accountStand{a: a, is: notCached}, p.looksBy(t, rel)
	if past, wrong := a.Past.Is(j.ID, look, now); past {
		p.wrong[hash] = p.wrong[hash] || wrong
		return nil, no, nil
	}
	all := []string{hash}
	for _, other := range hashes(also) {
		if !slices.Contains(all, other) {
			all = append(all, other)
		}
	}
	said, err := a.Cached(ctx, all)
	if err != nil {
		return ends(err)
	}
	switch cached, known := said[hash]; {
	case !known && (j.Reason == keep.ReasonPicked || j.Kind == keep.JobSeason || p.repairs):
		return ends(debrid.ErrListIncomplete) // there is no other release
	case !known:
		return nil, accountStand{a: a, is: notCached, until: now.Add(silentAgain), why: debrid.ErrListIncomplete}, nil
	case !cached:
		return nil, no, nil
	}
	// It is there. Whether it has the title's file is answered as for any item. If that gives
	// no copy, no other account is asked for this item in its place.
	item := itemKey{a.ProviderID, a.Fingerprint, hash, core.ServedItem(hash)}
	forget := p.recall(a.Fingerprint, hash, item.id)
	p.states[item] = debrid.ObservedFinished
	files := probes{prefix: sha256.New()}
	files.candidate(rel, p)
	d, outcome, err := p.torrent(ctx, t, rel, &files, now)
	if outcome == "matched" {
		return &d, at, nil
	}
	forget()
	switch {
	case ctx.Err() != nil:
		return nil, at, ctx.Err()
	case outcome == "missing":
		if err == nil {
			err = vault.ErrPayloadMissing
		}
		return nil, at, err
	case err != nil && debrid.KeepPreSendOf(err) != debrid.KeepPreSendRefused:
		return ends(err)
	case files.exhausted:
		return ends(debrid.ErrKeepRequestsSpent)
	}
	a.Past.Add(j.ID, look, p.wrong[hash], now)
	return nil, no, nil
}

// looksBy names a look at the files of rel for t, by all that a person or a source may correct
// of it: with one of these changed it is another look.
func (p *pass) looksBy(t *core.Title, rel core.Release) string {
	by := sha256.New()
	_ = json.NewEncoder(by).Encode([]any{rel.InfoHash, rel.Name, rel.Target, p.marked, t.Type, t.Title, t.Year, t.ShowTitle, t.Season, t.Episode, t.AbsoluteEpisode})
	return string(by.Sum(nil))
}

// wentPast has the services without items forget what the search of the job was past: it came to
// its end, and the next one begins with its first release.
func (p *pass) wentPast(j keep.Job) {
	for _, a := range p.accounts {
		if a.Past != nil {
			a.Past.End(j.ID)
		}
	}
}

// need is what the title waits for that the paused account s is to take. A step that could not
// ask a service without items for all goes on at its own time, and nobody hands it out before.
func (s accountStand) need() string {
	if s.a.Cached != nil && errors.Is(s.why, debrid.ErrKeepRequestsSpent) {
		return ""
	}
	return needOf(s.why)
}

// anyUncached reports that a release is kept from the title by nothing but that no service has
// it cached now. That is no failure and used no try: it is as if it was not found yet.
func (w *walk) anyUncached() bool { return len(w.uncached) > 0 }

// onlyServed reports that nothing but services without items could be asked for a release, and
// that none has it.
func onlyServed(of []accountStand) bool {
	some := false
	for _, s := range of {
		switch s.is {
		case notCached:
			some = true
		case neverTakes, takesNone, trialStays:
		default:
			return false
		}
	}
	return some
}

package match

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A full account is passed over: the next one in the owner's order is asked at
// once, and only if none is left the job waits (keep.NoRoom). That an account is
// full is what it said to an add that was sent, and every job of the household
// knows it (keep.Store.FullAccounts). One that takes none for a moment (waitedFor) is
// waited for, full or paused.

const (
	// waitedFor is how soon an account that is full or paused has to take adds again for
	// a title to wait for it. Copies should not scatter over the accounts for a few minutes.
	waitedFor = keep.AccountWaited
	// fullFor is how long an account is taken to be full whose space is used up, if it
	// names no time: somebody has to delete something first.
	fullFor = keep.HeldFor
	// activeFullFor is that for one that has too many downloads now. One of them ends by
	// itself, often within minutes, and it need not be Keep's. It is more than waitedFor,
	// so that the next account is asked meanwhile.
	activeFullFor = 30 * time.Minute
)

// takes reports that a title waits for the account a to take an add.
func takes(a debrid.KeepInventory) bool { return !a.NoAdds && !a.Left }

// takers are the accounts that may take the add of this job. What is put back goes
// only to the account that lost it.
func (p *pass) takers() (credentials []string) {
	for _, a := range p.accounts {
		if takes(a) && (!p.repairs || a.Fingerprint == p.repair.Account) {
			credentials = append(credentials, a.CredentialFP)
		}
	}
	return credentials
}

// rooms is what a step knows of the full accounts.
type rooms struct {
	full map[string]time.Time // by their credential, until when
	none time.Time            // all are, and until when (keep.NoRoom)
	soon time.Time            // the first of them has room; zero: none is full
}

func (p *pass) rooms(ctx context.Context, now time.Time) (out rooms, err error) {
	takers := p.takers()
	if out.full, err = p.Store.FullAccounts(ctx, takers, now); err != nil {
		return out, err
	}
	return out.with(takers, "", time.Time{}), nil
}

// with is what is known once credential is full until then, too.
func (r rooms) with(takers []string, credential string, until time.Time) rooms {
	if credential != "" {
		r.full[credential] = until
	}
	r.none, r.soon = keep.NoRoom(takers, r.full), time.Time{}
	for _, at := range r.full {
		r.soon = sooner(r.soon, at)
	}
	return r
}

// nameWait has r say for which account the title waits, from the first minute on, and what that
// has to take: "" if something else may be had for the title before.
func (p *pass) nameWait(r *runner.Result, a debrid.KeepInventory, need string, released time.Time) {
	r.WaitProviderID, r.WaitAccountFP, r.WaitNeed, r.ReleaseDate = a.ProviderID, a.Fingerprint, need, released
}

// nameFull is that for the full account that has room first, of several the first in the
// owner's order.
func (p *pass) nameFull(r *runner.Result, w *walk, need string) {
	first := -1
	for i, a := range p.accounts {
		if at := w.rooms.full[a.CredentialFP]; takes(a) && !at.IsZero() && (first < 0 || at.Before(w.rooms.full[p.accounts[first].CredentialFP])) {
			first = i
		}
	}
	if first >= 0 {
		p.nameWait(r, p.accounts[first], need, w.released)
	}
}

// needOf is what an account has to take that did not take an add for why.
func needOf(why error) string {
	if debrid.KeepNeedsDownload(why) {
		return keep.NeedDownload
	}
	return keep.NeedAdd
}

// waitsSince is since when the title waits for an account without a break, now if it does
// not yet. An upgrade has a copy to play, and holds on to no account (soon).
func (p *pass) waitsSince() time.Time {
	j := p.job
	switch {
	case p.up != nil:
		return p.now.Add(-waitedFor)
	case j.WaitsSince().IsZero() || j.WaitsSince().After(p.now):
		return p.now
	}
	return j.WaitsSince()
}

// waitsFor reports that an account that said err, and was sent nothing, takes the add at
// another time.
func waitsFor(err error) bool {
	is := debrid.KeepPreSendOf(err)
	return is == debrid.KeepPreSendWait || is == debrid.KeepPreSendLater
}

// waitForRoom ends a step in which nothing is left but torrents that a full
// account may take, rel the first of them. again is the earliest time that one of
// them may be taken for another reason, zero for none: the job has one time, and
// if that is it, it waits for no room.
func (p *pass) waitForRoom(j keep.Job, r runner.Result, w *walk, rel *core.Release, again time.Time) runner.Result {
	r.Verdict, r.Found, r.FoundContent, r.SelectionStop, r.StopUntil = runner.Retry, rel.ID, rel.TorrentInfoHash(), "", time.Time{}
	until, why := w.rooms.soon, error(core.ErrDownloadLimit)
	if !again.IsZero() && again.Before(until) {
		until, why = again, &keep.ExcludedError{Until: again}
	} else {
		p.nameFull(&r, w, keep.NeedAdd)
	}
	r.Err = &core.SourceCooldownError{Until: until, Cause: why}
	if j.Kind == keep.JobSeason || p.repairs || p.up != nil {
		r.NoRoom = until
	}
	return r
}

// saidNo is what an account said no to an add that was sent, where that is about
// the account alone (keep.Settlement.No); "" if it is about the content.
func saidNo(err error) string {
	switch debrid.KeepNoOf(err) {
	case debrid.KeepNoBlocked:
		return keep.NoBlocked
	case debrid.KeepNoDeclined:
		return keep.NoDeclined
	case debrid.KeepNoTooLarge:
		return keep.NoTooLarge
	case debrid.KeepNoUncached:
		return keep.NoUncached
	}
	return ""
}

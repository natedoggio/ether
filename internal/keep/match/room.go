package match

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A full account is passed over: the next one in the owner's order is asked at
// once, and only if none is left the job waits (keep.NoRoom). That an account is
// full is what it said to an add that was sent, and every job of the household
// knows it (keep.Store.FullAccounts). One that takes none for a moment by what is
// said before a send is waited for, as is a full one that has room soon.

const (
	// waitedFor is how soon a full account has to have room for a title to wait
	// for it. Copies should not scatter over the accounts for a few minutes.
	waitedFor = 15 * time.Minute
	// fullFor is how long an account is taken to be full that names no time.
	fullFor = keep.HeldFor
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

// besides reports that an account other than credential is full, and so was not
// asked for what that one said no to.
func (r rooms) besides(credential string) bool {
	for full := range r.full {
		if full != credential {
			return true
		}
	}
	return false
}

// nameFull has r say which full account the title waits for: the first in the
// owner's order, though another may have room before it. So a title goes on
// waiting for the same one, and is warned of in time, and all wait for one.
func (p *pass) nameFull(r *runner.Result, w *walk) {
	for _, a := range p.accounts {
		if takes(a) && !w.rooms.full[a.CredentialFP].IsZero() {
			r.WaitProviderID, r.WaitAccountFP, r.ReleaseDate = a.ProviderID, a.Fingerprint, w.released
			return
		}
	}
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
		p.nameFull(&r, w)
		r.Anew = j.CountsAnew()
	}
	r.Err = &core.SourceCooldownError{Until: until, Cause: why}
	if j.Kind == keep.JobSeason || p.repairs || p.up != nil {
		r.NoRoom = until
	}
	return r
}

// saidNo is what an account said no to an add that was sent, while a full one was
// not asked (keep.Settlement.No); "" if that is about the content.
func saidNo(err error) string {
	switch debrid.KeepNoOf(err) {
	case debrid.KeepNoBlocked:
		return keep.NoBlocked
	case debrid.KeepNoDeclined:
		return keep.NoDeclined
	case debrid.KeepNoUncached:
		return keep.NoUncached
	}
	return ""
}

// searchForPlace is how often a title that waits for a download place is searched for all the
// same: what is cached or on Usenet by then needs none.
const searchForPlace = 24 * time.Hour

// waitsForPlace says that a job goes on waiting for a download place without another search:
// nobody waits for its title, and no account that may take its add has a place. An account
// that a download of the title has failed on already is not one of them. It goes on waiting
// for the account it has waited for, or the first in the owner's order, which is warned of
// in time.
func (p *pass) waitsForPlace(ctx context.Context, j keep.Job, released, now time.Time) (r runner.Result, waits bool, err error) {
	waited := j.Outcome == keep.JobWaiting && j.Reason == keep.ReasonWaitingForSlot || j.Outcome == keep.JobWaitedTooLong
	if p.Place == nil || !waited || !p.downloads() {
		return r, false, nil
	}
	if alone, err := p.unattended(ctx, j); err != nil || !alone {
		return r, false, err
	}
	if !now.Before(keep.SearchedAt(j.ResumeRelease).Add(searchForPlace)) {
		return r, false, nil
	}
	if p.load(ctx, now) != nil {
		return r, false, nil // what follows says so
	}
	rooms, err := p.rooms(ctx, now)
	if err != nil {
		return r, false, err
	}
	var until time.Time
	for _, a := range p.accounts {
		if !takes(a) || p.repairs && a.Fingerprint != p.repair.Account ||
			slices.ContainsFunc(j.Attempts, func(t keep.Attempt) bool { return t.Account == a.Fingerprint }) {
			continue
		}
		at := rooms.full[a.CredentialFP]
		if at.IsZero() {
			at = p.Place(ctx, a.ProviderID)
		}
		if at.IsZero() {
			return r, false, nil
		}
		until = sooner(until, at)
		if r.WaitAccountFP == "" || a.Fingerprint == j.WaitAccountFP {
			r.WaitProviderID, r.WaitAccountFP, r.ReleaseDate = a.ProviderID, a.Fingerprint, released
		}
	}
	r.NoPlace = true
	r.Err = &core.SourceCooldownError{Until: until, Cause: core.ErrWaitingForSlot}
	return r, !until.IsZero(), nil
}

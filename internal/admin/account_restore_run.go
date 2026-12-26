package admin

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/debrid"
)

var errRestoreCrashed = errors.New("the restore ended unexpectedly")

func newRestoreRun(p *restorePreview, account string, now time.Time) *jobRun {
	r := newJobRun(jobRestore, p.plan.ProviderID, account, now)
	r.sent, r.remaining, r.mayDownload = p.sent, len(p.open), p.mayDownload
	for i, row := range p.plan.Rows {
		if row.Outcome == "" {
			continue // not chosen
		}
		r.rows[i] = row
		r.chosen = append(r.chosen, i)
		r.outcomes[row.Outcome]++
		if row.Outcome != string(debrid.RestoreSkipped) {
			r.logged[i] = row.Outcome
		}
	}
	r.jobStatus.chosen = len(r.chosen)
	return r
}

// Plan says what putting the backup back would do, and until when the token
// is good. Without a token noRestore says why, or there is nothing to choose.
func (d *DebridAccounts) Plan(ctx context.Context, backup, provider string) (plan AccountRestorePlan, expires time.Time, noRestore, err error) {
	last, err := d.idle(jobRestore)
	if err != nil {
		return plan, expires, nil, err // before the account is read
	}
	p, err := d.backups.preview(ctx, backup, provider)
	if err != nil {
		return plan, expires, nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.busy(); err != nil {
		return plan, expires, nil, err
	}
	if d.jobs[jobRestore] != last {
		// A whole restore ran meanwhile. What it left stays on offer.
		return plan, expires, nil, errRestorePlan
	}
	noRestore = d.accounts.RestoreReady(provider)
	if plan, err = d.backups.offer(p, noRestore == nil); err != nil {
		return plan, expires, nil, err
	}
	expires, _ = d.backups.expires(plan.Token)
	return plan, expires, noRestore, nil
}

// Start begins a restore of the chosen rows, or goes on with one that ended
// with rows left, and returns once it is noted: the token is spent. What can
// be refused without asking the provider is refused here, and the token stays
// good.
func (d *DebridAccounts) Start(ctx context.Context, token string, choice AccountRestoreChoice) (jobStatus, error) {
	r, p, undo, err := d.reserve(ctx, token, choice)
	if err != nil {
		return jobStatus{}, err
	}
	access, _ := RequestAccess(ctx)
	return d.launch(r, access, undo, jobWork{
		pass: func(ctx context.Context) (time.Time, error) {
			return d.backups.work(ctx, &p, func(step restoreStep) error { return d.restored(ctx, access, r, step) })
		},
		left: func() (sent, open int) { return p.sent, len(p.open) },
		offer: func(ended time.Time, err error) string {
			// After a crash nobody knows what p is worth, and the plan of another
			// account is worth nothing.
			if len(p.open) == 0 || errors.Is(err, errRestoreCrashed) || errors.Is(err, debrid.ErrRestoreAccount) {
				return ""
			}
			token, _ := d.backups.goOn(p, ended)
			return token
		},
	})
}

// reserve makes the restore the one that runs, with the plan as its own. undo
// takes that back when it did not begin.
func (d *DebridAccounts) reserve(ctx context.Context, token string, choice AccountRestoreChoice) (r *jobRun, p restorePreview, undo func(), err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.busy(); err != nil {
		return nil, p, nil, err
	}
	p, putBack, err := d.backups.take(ctx, token, choice, func(p *restorePreview) error {
		provider := p.plan.ProviderID
		if err := d.accounts.RestoreReady(provider); err != nil {
			return err
		}
		if !p.mayDownload && d.accounts.RestoreNeedsAgreement(provider) {
			return debrid.ErrRestoreDownloads
		}
		r = newRestoreRun(p, d.accountName(provider), d.backups.now())
		return nil
	})
	if err != nil {
		return nil, p, nil, err
	}
	back := d.take(r)
	return r, p, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		back()
		putBack()
	}, nil
}

// restored takes in what became of a row of a restore, and leaves an entry in
// the audit log when the account was changed for it or the torrent is back.
func (d *DebridAccounts) restored(ctx context.Context, access Access, r *jobRun, step restoreStep) error {
	row := step.row
	before, known := d.stepped(r, step.index, row, step.sent, step.open)
	added := row.Outcome == string(debrid.RestoreAdded)
	if !step.sent && !step.asked && !step.selected && (before == row.Outcome || !known && !added) {
		return nil
	}
	label := "Asked a debrid account for a torrent"
	switch {
	case added:
		label = "Put a torrent back on a debrid account"
	case !step.sent && !step.asked && step.selected:
		label = "Chose the files of a torrent on a debrid account"
	}
	// Strings always encode.
	details, _ := json.Marshal(map[string]string{"hash": row.Hash, "account": r.account, "accountId": r.provider, "outcome": row.Outcome})
	return d.tell(ctx, access, r, step.index, auditlog.Entry{Action: auditlog.AccountRestoreAction, Label: label, Target: row.Filename, Details: details})
}

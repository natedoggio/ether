package admin

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/debrid"
)

type AccountRestorePlan struct {
	ProviderID, Token string
	Rows              []AccountRestoreRow
	// MayDownload: what is no longer cached starts to download on this
	// account and stays there. With the server's downloads off, Apply needs
	// the person's agreement.
	MayDownload bool
}

// AccountRestoreChoice is what the person chose. Without Rows, Apply goes on
// with an unfinished restore.
type AccountRestoreChoice struct {
	Rows []int // of the plan
	// MayDownload is the person's agreement to downloads, for this restore
	// only. It stays with the token and is never assumed.
	MayDownload bool
}

type AccountRestoreRow struct {
	Filename, Hash, Action, Outcome string
	// Action is "add", "private", "duplicate" or a debrid.RestoreAction.
	Reason string // of an action or an outcome that needs one
	// added: this restore has added it, or found it added by an earlier one.
	added bool
}

// canChoose reports a row a restore can do something about.
func (r AccountRestoreRow) canChoose() bool {
	return r.Action == "add" || r.Action == string(debrid.RestoreActSelect)
}

// mayAdd reports a row that was shown as one to add, and was not added yet.
func (r AccountRestoreRow) mayAdd() bool { return r.Action == "add" && !r.added }

// accountRestorer is one restore run (debrid.AccountRestore).
type accountRestorer interface {
	Restore(hash, name string, add bool) (outcome debrid.RestoreOutcome, reason, stop error)
	// Sent counts the adds that left, Selected the choices of files.
	Sent() int
	Asked() int
	Selected() int
	// Listing is what a run that goes on starts from.
	Listing() *debrid.RestoreListing
	Close()
}

// AccountRestoreResult is what one Apply did. The restore is finished when
// Remaining is 0. Each chosen row has an Outcome, and a Reason unless it
// speaks for itself. Otherwise Apply with Token and no rows, not before
// GoesOn, goes on with the remaining rows and repeats none. Rows whose item
// is there and still needs something come last, and so does a row that ended
// a run with an error, so they hold up no other.
type AccountRestoreResult struct {
	Rows            []AccountRestoreRow
	Sent, Remaining int // adds sent since the plan; chosen rows not decided yet
	Token           string
	GoesOn          time.Time
}

type restorePreview struct {
	backup              string
	number              uint64 // see AccountBackups.previews
	open                []int  // rows left by an Apply that did not finish
	sent                int
	mayDownload         bool
	listing             *debrid.RestoreListing // of the last Apply
	plan                AccountRestorePlan
	owner               int64
	expires             time.Time
	account, credential string
}

var (
	errRestorePlan   = errors.New("account restore changed or expired, preview again")
	errRestoreChoice = fmt.Errorf("choose rows of the plan that can be put back: %w", errRestorePlan)
	errAccountPlans  = errors.New("too many account previews")
)

// restoreStep is what one run made of one row.
type restoreStep struct {
	index int
	row   AccountRestoreRow
	// sent: an add left. selected: a choice of files left, or may have.
	// asked: an add left whose row is not decided (debrid.RestoreAsked).
	sent, selected, asked bool
	open                  bool // the next run goes on with the row
}

func (b *AccountBackups) restoreAccount(ctx context.Context, provider string) (debrid.Observation, map[string]debrid.RestoreAction, error) {
	o := b.read(ctx, provider)
	if o.ProviderID != provider || !o.CompleteForRestore() {
		return o, nil, errors.Join(debrid.ErrListIncomplete, o.Err)
	}
	listed, err := b.actions(ctx, o)
	return o, listed, err
}

// Plan replaces any earlier confirmation for this backup.
func (b *AccountBackups) Plan(ctx context.Context, id, provider string) (AccountRestorePlan, error) {
	p, err := b.preview(ctx, id, provider)
	if err != nil {
		return AccountRestorePlan{}, err
	}
	return b.offer(p, true)
}

// preview reads what putting the backup back would do. Nobody can apply it
// before it is offered.
func (b *AccountBackups) preview(ctx context.Context, id, provider string) (restorePreview, error) {
	var none restorePreview
	owner, err := backupOwner(ctx)
	if err != nil {
		return none, err
	}
	b.mu.Lock()
	b.previews++
	number := b.previews
	b.mu.Unlock()
	data, err := b.Download(ctx, id)
	if err != nil {
		return none, err
	}
	rows, err := decodeAccount(data)
	if err != nil {
		return none, err
	}
	if err := b.can(provider); err != nil {
		return none, err
	}
	o, listed, err := b.restoreAccount(ctx, provider)
	if err != nil {
		return none, err
	}
	hashes := make([]string, len(rows))
	marked := map[string]bool{} // by the backup, on any row of the torrent
	sizes := map[string]int64{} // the largest of the torrent's rows that are from this kind of account
	for i, r := range rows {
		hashes[i] = r.Hash
		marked[r.Hash] = marked[r.Hash] || r.Private
		if r.Provider == o.Kind {
			sizes[r.Hash] = max(sizes[r.Hash], r.Size)
		}
	}
	private, err := b.private(ctx, hashes)
	if err != nil {
		return none, err
	}
	plan := AccountRestorePlan{ProviderID: provider, MayDownload: b.mayDownload(provider)}
	inPart := o.InPart()
	seen := make(map[string]bool, len(rows))
	for _, r := range rows {
		if seen[r.Hash] {
			// One torrent is one choice, whatever the names are.
			plan.Rows = append(plan.Rows, AccountRestoreRow{Filename: r.Filename, Hash: r.Hash, Action: "duplicate", Reason: "same torrent as another row"})
			continue
		}
		seen[r.Hash] = true
		row := AccountRestoreRow{Filename: r.Filename, Hash: r.Hash, Action: string(listed[r.Hash])}
		if private := marked[r.Hash] || private[r.Hash]; private && row.Action == "" {
			row.Action, row.Reason = "private", debrid.ErrRestorePrivate.Error()
		} else if private && row.Action == string(debrid.RestoreActSelect) {
			row.Action, row.Reason = string(debrid.RestoreActWaiting), debrid.ErrRestorePrivate.Error()
		} else if row.Action == "" {
			row.Action = "add"
		} else if row.Action == string(debrid.RestoreActPresent) && inPart(r.Hash, sizes[r.Hash]) {
			row.Action, row.Reason = string(debrid.RestoreActPartial), debrid.ErrRestorePartial.Error()
		}
		plan.Rows = append(plan.Rows, row)
	}
	return restorePreview{backup: id, number: number, plan: plan, owner: owner, account: o.AccountFP, credential: o.CredentialFP}, nil
}

// offer ends any earlier plan of p's backup and gives p a token, when it may
// have one and there is something to choose. A preview that started after p
// stays. It keeps a private snapshot, so the caller can choose indices but
// cannot change the rows.
func (b *AccountBackups) offer(p restorePreview, token bool) (AccountRestorePlan, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.previewed[p.backup] > p.number {
		return AccountRestorePlan{}, errRestorePlan
	}
	if b.previewed == nil {
		b.previewed = make(map[string]uint64)
	}
	b.previewed[p.backup] = p.number
	delete(b.plans, p.backup)
	if !token || !slices.ContainsFunc(p.plan.Rows, AccountRestoreRow.canChoose) {
		return p.plan, nil
	}
	now := b.now()
	for key, old := range b.plans {
		if !now.Before(old.expires) {
			delete(b.plans, key)
		}
	}
	if len(b.plans) >= maxImportPreviews {
		return AccountRestorePlan{}, errAccountPlans
	}
	plan := p.plan
	plan.Rows = slices.Clone(plan.Rows)
	plan.Token = b.keep(p, now)
	return plan, nil
}

// keep makes p the plan of its backup, with a new token that is good for a
// while after from. b.mu is held.
func (b *AccountBackups) keep(p restorePreview, from time.Time) string {
	if b.plans == nil {
		b.plans = make(map[string]restorePreview)
	}
	p.plan.Token, p.expires = rand.Text(), from.Add(providerImportTTL)
	b.plans[p.backup] = p
	return p.plan.Token
}

// goOn offers what an unfinished restore left, unless its backup was
// previewed again meanwhile.
func (b *AccountBackups) goOn(p restorePreview, from time.Time) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, newer := b.plans[p.backup]; newer {
		return "", false
	}
	return b.keep(p, from), true
}

// expires says until when a token is good; false when it is not any more.
func (b *AccountBackups) expires(token string) (time.Time, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.plans {
		if p.plan.Token == token && b.now().Before(p.expires) {
			return p.expires, true
		}
	}
	return time.Time{}, false
}

// take hands over what the token stands for, its open rows being the ones to
// work on. From then on the token is spent and the caller alone has the plan.
// accept, when set, has the last word. A refusal leaves the token good, and
// putBack makes it good again when nothing was begun.
func (b *AccountBackups) take(ctx context.Context, token string, choice AccountRestoreChoice, accept func(*restorePreview) error) (p restorePreview, putBack func(), err error) {
	owner, err := backupOwner(ctx)
	if err != nil {
		return restorePreview{}, nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, offered := range b.plans {
		p := offered
		if p.plan.Token != token || p.owner != owner || !b.now().Before(p.expires) {
			continue
		}
		if err := p.choose(choice.Rows); err != nil {
			return restorePreview{}, nil, err
		}
		p.mayDownload = p.mayDownload || choice.MayDownload
		if accept != nil {
			if err := accept(&p); err != nil {
				return restorePreview{}, nil, err
			}
		}
		delete(b.plans, id)
		return p, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if _, newer := b.plans[id]; !newer {
				b.plans[id] = offered
			}
		}, nil
	}
	return restorePreview{}, nil, errRestorePlan
}

// choose opens the given rows of a plan. An unfinished restore has its open
// rows and takes no others.
func (p *restorePreview) choose(rows []int) error {
	if len(p.open) > 0 {
		if len(rows) > 0 {
			return errRestoreChoice
		}
		return nil
	}
	if len(rows) == 0 || len(rows) > len(p.plan.Rows) {
		return errRestoreChoice
	}
	seen := make(map[int]bool, len(rows))
	for _, i := range rows {
		if i < 0 || i >= len(p.plan.Rows) || seen[i] || !p.plan.Rows[i].canChoose() {
			return errRestoreChoice
		}
		seen[i] = true
	}
	p.open, p.plan.Rows = slices.Clone(rows), slices.Clone(p.plan.Rows)
	for _, i := range rows {
		p.plan.Rows[i].Outcome = string(debrid.RestoreSkipped)
	}
	return nil
}

// Apply restores the chosen rows of a plan, or goes on with an unfinished
// restore when no rows are chosen. It consumes the token before the account is
// read again. A row that cannot be restored has its own outcome and stops
// no other. A wait is not an error: the result says when to go on. An error
// ended this Apply; unless the account is another one, the rows it did not
// reach can still be gone on with.
func (b *AccountBackups) Apply(ctx context.Context, token string, choice AccountRestoreChoice) (AccountRestoreResult, error) {
	p, _, err := b.take(ctx, token, choice, nil)
	if err != nil {
		return AccountRestoreResult{}, err
	}
	at, stop := b.work(ctx, &p, nil)
	out := AccountRestoreResult{Rows: slices.Clone(p.plan.Rows), Sent: p.sent, Remaining: len(p.open)}
	if len(p.open) == 0 || errors.Is(stop, debrid.ErrRestoreAccount) {
		return out, stop
	}
	next, ok := b.goOn(p, at)
	if !ok {
		return out, errors.Join(stop, errRestorePlan)
	}
	out.Token, out.GoesOn = next, at
	return out, stop
}

// work is one run over the open rows of p, which it leaves with those that
// are not decided. A wait is not an error: goesOn says when to go on.
func (b *AccountBackups) work(ctx context.Context, p *restorePreview, each func(restoreStep) error) (goesOn time.Time, err error) {
	left, stop := b.restore(ctx, p, p.open, each)
	p.open = left
	now := b.now()
	at, waits := debrid.RestoreGoesOn(stop, now)
	switch {
	case stop == nil:
		return now.Add(debrid.RestoreRetry), nil // rows are open on their own account
	case waits && ctx.Err() == nil:
		return at, nil
	}
	return now, stop
}

// restore works through the chosen rows and returns the ones not decided.
// each, when set, hears of a row before the next one is asked for, and can
// end the run.
func (b *AccountBackups) restore(ctx context.Context, p *restorePreview, chosen []int, each func(restoreStep) error) (left []int, stop error) {
	run, err := b.begin(ctx, debrid.RestoreStart{ProviderID: p.plan.ProviderID, AccountFP: p.account, CredentialFP: p.credential, MayDownload: p.mayDownload, Listing: p.listing})
	if err != nil {
		return chosen, err
	}
	defer run.Close()
	defer func() { p.sent, p.listing = p.sent+run.Sent(), run.Listing() }()
	for n, i := range chosen {
		row, sent, selected := &p.plan.Rows[i], run.Sent(), run.Selected()
		asked := run.Asked()
		outcome, reason, stop := run.Restore(row.Hash, row.Filename, row.mayAdd())
		// Not of an add that the account turned away: that row may be added later.
		row.added = row.added || run.Sent() > sent || outcome == debrid.RestoreChoosing || outcome == debrid.RestoreUnread
		row.Outcome, row.Reason = string(outcome), ""
		if reason != nil {
			row.Reason = reason.Error()
		}
		open := outcome.OpenAfter(stop)
		if each != nil {
			if err := each(restoreStep{index: i, row: *row, sent: run.Sent() > sent, selected: run.Selected() > selected, asked: run.Asked() > asked, open: open}); err != nil {
				if open {
					left = append(left, i)
				}
				return slices.Concat(chosen[n+1:], left), err
			}
		}
		if open {
			if _, waits := debrid.RestoreGoesOn(stop, b.now()); waits && outcome == debrid.RestoreSkipped {
				return slices.Concat(chosen[n:], left), stop // it keeps its place
			}
			left = append(left, i) // an error may last: the others go first
		}
		if stop != nil {
			return slices.Concat(chosen[n+1:], left), stop
		}
	}
	return left, nil
}

package admin

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// A clean-up removes items the owner chose from a debrid account. The order is
// fixed, and the debrid service holds to it, not this code: a preview, the
// owner's choice, a token that names exactly that choice, the token sent back,
// a backup of the chosen items, and then one removal after the other, each
// checked again (debrid/cleanup_confirm.go).

// CleanupHost is what a clean-up asks the rest of the server.
type CleanupHost struct {
	// Sources decide what may go.
	Sources debrid.CleanupSources
	// KeptFor names the titles Keep holds each torrent for, and LastUsed says
	// when each was last used, as far as that is recorded. Both are only shown.
	KeptFor  func(ctx context.Context, hashes []string) (map[string][]core.Title, error)
	LastUsed func(ctx context.Context, hashes []string) (map[string]time.Time, error)
}

// accountCleaner makes previews (debrid.Service).
type accountCleaner interface {
	CanCleanup(ctx context.Context, providerID string) error
	CleanupSettled(ctx context.Context) error
	PreviewCleanup(ctx context.Context, providerID string, src debrid.CleanupSources) (*debrid.CleanupPreview, debrid.Observation, []debrid.CleanupUse, error)
}

var (
	errCleanupRunning = errors.New("a clean-up is running on this server")
	errCleanupCrashed = errors.New("the clean-up ended unexpectedly")
	errCleanupFilter  = errors.New("no such filter or order")
	errCleanupMany    = errors.New("more items than one confirmation covers")
)

// cleanupGroup is the one group of the list an item belongs to.
type cleanupGroup string

const (
	cleanupRemovable cleanupGroup = "removable" // nothing keeps it
	cleanupUsed      cleanupGroup = "used"      // only that it was used before, which the owner can set aside
	cleanupKept      cleanupGroup = "kept"      // Keep holds it, or another copy of it
	cleanupOther     cleanupGroup = "other"     // anything else keeps it
)

func groupOf(use debrid.CleanupUse) cleanupGroup {
	switch {
	case !use.Protected():
		return cleanupRemovable
	case use.OnlyUsed():
		return cleanupUsed
	case slices.ContainsFunc(use.Reasons, func(r debrid.CleanupReason) bool {
		return r == debrid.CleanupKept || r == debrid.CleanupKeptCopy || r == debrid.CleanupKeptUnread
	}):
		return cleanupKept
	}
	return cleanupOther
}

// cleanupItem is an item of the account as the preview showed it.
type cleanupItem struct {
	index      int
	name, hash string
	folded     string // the name, to search in
	size       int64
	added      time.Time // zero when it cannot be read
	state      string
	group      cleanupGroup
	reasons    []debrid.CleanupReason
	copies     int  // of its torrent on the account, itself included
	spare      bool // it is not the copy that stays
	keptFor    []core.Title
	lastUsed   time.Time
}

// cleanupSnapshot is a preview as the owner reads it. It is never changed. What
// was chosen and confirmed, the preview itself knows.
type cleanupSnapshot struct {
	id                string
	owner             int64
	provider, account string
	preview           *debrid.CleanupPreview
	items             []cleanupItem
	complete          bool // the account has nothing that is not among the items
}

func (d *DebridAccounts) canCleanup(ctx context.Context, provider string) error {
	if d.cleaner == nil {
		return debrid.ErrCleanupUnavailable
	}
	return d.cleaner.CanCleanup(ctx, provider)
}

// PreviewCleanup reads the account once and keeps what every item is and what
// keeps it. It ends the account's preview before it.
func (d *DebridAccounts) PreviewCleanup(ctx context.Context, provider string) (*cleanupSnapshot, error) {
	owner, err := backupOwner(ctx)
	if err != nil {
		return nil, err
	}
	if err := d.canCleanup(ctx, provider); err != nil {
		return nil, err
	}
	last, err := d.idle(jobCleanup)
	if err != nil {
		return nil, err // before the account is read
	}
	preview, o, uses, err := d.cleaner.PreviewCleanup(ctx, provider, d.Cleanup.Sources)
	if err != nil {
		return nil, err
	}
	snap := &cleanupSnapshot{id: rand.Text(), owner: owner, provider: provider, account: d.accountName(provider), preview: preview,
		items: cleanupItems(preview, o, uses), complete: o.CompleteForBackup(len(o.Rows))}
	d.describe(ctx, snap.items)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.busy(); err != nil {
		return nil, err
	}
	if d.jobs[jobCleanup] != last {
		return nil, debrid.ErrCleanupPreview // a whole clean-up ran meanwhile
	}
	d.dropPreviews()
	if d.previews == nil {
		d.previews = map[string]*cleanupSnapshot{}
	}
	if d.previews[provider] == nil && len(d.previews) >= maxImportPreviews {
		return nil, errAccountPlans
	}
	d.previews[provider] = snap
	return snap, nil
}

// dropPreviews forgets those nothing can be chosen from any more. mu is held.
func (d *DebridAccounts) dropPreviews() {
	now := d.backups.now()
	maps.DeleteFunc(d.previews, func(_ string, old *cleanupSnapshot) bool { return old.preview.Over(now) })
}

func cleanupItems(p *debrid.CleanupPreview, o debrid.Observation, uses []debrid.CleanupUse) []cleanupItem {
	items := make([]cleanupItem, len(o.Rows))
	for i, row := range o.Rows {
		shown := o.Display[row]
		name := cleanAccountName(shown.Name, row.Hash)
		items[i] = cleanupItem{index: i, name: name, folded: strings.ToLower(name), hash: row.Hash, size: max(shown.Size, 0), state: cleanupState(row),
			group: groupOf(uses[i]), reasons: uses[i].Reasons, copies: 1}
		if shown.Added.Unix() > 0 {
			items[i].added = shown.Added.UTC()
		}
	}
	for _, c := range p.Duplicates() {
		for _, i := range c.Rows {
			items[i].copies, items[i].spare = len(c.Rows), i != c.Stays
		}
	}
	return items
}

func cleanupState(row debrid.ObservedItem) string {
	switch {
	case row.Kind == debrid.ObservedQueue:
		return "queued"
	case row.State == debrid.ObservedFinished:
		return "finished"
	case row.State == debrid.ObservedTransfer:
		return "downloading"
	case row.State == debrid.ObservedAwaitSelection:
		return "awaiting_files"
	case row.State.Failed():
		return "failed"
	}
	return "unknown"
}

// describe adds what is only shown. What cannot be read is left out.
func (d *DebridAccounts) describe(ctx context.Context, items []cleanupItem) {
	hashes := map[cleanupGroup][]string{}
	for _, it := range items {
		hashes[it.group] = append(hashes[it.group], it.hash)
	}
	if read := d.Cleanup.KeptFor; read != nil && len(hashes[cleanupKept]) > 0 {
		titles, err := read(ctx, hashes[cleanupKept])
		if err != nil {
			d.log.WarnContext(ctx, "The titles of kept items could not be read", "component", "admin", "err", err)
		}
		for i := range items {
			if items[i].group == cleanupKept {
				items[i].keptFor = titles[items[i].hash]
			}
		}
	}
	if read := d.Cleanup.LastUsed; read != nil && len(hashes[cleanupUsed]) > 0 {
		used, err := read(ctx, hashes[cleanupUsed])
		if err != nil {
			d.log.WarnContext(ctx, "When items were last used could not be read", "component", "admin", "err", err)
		}
		for i := range items {
			if items[i].group == cleanupUsed {
				items[i].lastUsed = used[items[i].hash]
			}
		}
	}
}

// snapshot is a stored preview of the owner's, while it is good and the
// clean-up is on.
func (d *DebridAccounts) snapshot(ctx context.Context, id string) (*cleanupSnapshot, error) {
	owner, err := backupOwner(ctx)
	if err != nil {
		return nil, err
	}
	if err := d.canCleanup(ctx, ""); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dropPreviews()
	for _, snap := range d.previews {
		if snap.id == id && snap.owner == owner {
			return snap, nil
		}
	}
	return nil, debrid.ErrCleanupPreview
}

// cleanupQuery asks for a part of the list. The zero value is all of it, the
// largest first.
type cleanupQuery struct {
	name          string // part of it, in any case
	filter        string // a cleanupGroup, or "spare"
	sort          string // size, added or name
	ascending     bool
	offset, limit int
}

type cleanupTotal struct {
	Items int   `json:"items"`
	Bytes int64 `json:"bytes"`
}

func (t *cleanupTotal) add(it cleanupItem) { t.Items, t.Bytes = t.Items+1, t.Bytes+it.size }

const cleanupSpare = "spare"

// list is a page of the items, how many match, and how many there are of the
// searched ones in each filter.
func (c *cleanupSnapshot) list(q cleanupQuery) (page []cleanupItem, total cleanupTotal, totals map[string]*cleanupTotal, err error) {
	totals = map[string]*cleanupTotal{"all": {}, cleanupSpare: {}, string(cleanupRemovable): {}, string(cleanupUsed): {}, string(cleanupKept): {}, string(cleanupOther): {}}
	filter := cmp.Or(q.filter, "all")
	by := map[string]func(a, b cleanupItem) int{
		"size":  func(a, b cleanupItem) int { return cmp.Compare(a.size, b.size) },
		"added": func(a, b cleanupItem) int { return a.added.Compare(b.added) },
		"name":  func(a, b cleanupItem) int { return cmp.Compare(a.folded, b.folded) },
	}[cmp.Or(q.sort, "size")]
	if totals[filter] == nil || by == nil {
		return nil, total, nil, errCleanupFilter
	}
	name := strings.ToLower(strings.TrimSpace(q.name))
	for _, it := range c.items {
		if !strings.Contains(it.folded, name) {
			continue
		}
		in := []string{"all", string(it.group)}
		if it.spare {
			in = append(in, cleanupSpare)
		}
		for _, f := range in {
			totals[f].add(it)
		}
		if slices.Contains(in, filter) {
			page = append(page, it)
		}
	}
	slices.SortStableFunc(page, func(a, b cleanupItem) int {
		if q.ascending {
			return by(a, b)
		}
		return by(b, a)
	})
	return page[min(q.offset, len(page)):min(q.offset+q.limit, len(page))], *totals[filter], totals, nil
}

// ConfirmCleanup gives the token that confirms the removal of the chosen
// items. Nothing is removed before it is sent back.
func (d *DebridAccounts) ConfirmCleanup(ctx context.Context, id string, chosen []debrid.CleanupChoice) (snap *cleanupSnapshot, token string, expires time.Time, err error) {
	if snap, err = d.snapshot(ctx, id); err != nil {
		return nil, "", time.Time{}, err
	}
	token, expires, err = snap.preview.Confirm(ctx, snap.owner, chosen)
	return snap, token, expires, err
}

// cleanupPending is the outcome of a chosen item that is not decided.
const cleanupPending = "pending"

// cleanupRowState is what a clean-up knows of a chosen row besides.
type cleanupRowState struct {
	choice  debrid.CleanupChoice
	reasons []debrid.CleanupReason // that kept the item
}

func newCleanupRun(snap *cleanupSnapshot, chosen []debrid.CleanupChoice, now time.Time) *jobRun {
	r := newJobRun(jobCleanup, snap.provider, snap.account, now)
	r.cleanup = map[int]cleanupRowState{}
	for _, c := range chosen {
		it := snap.items[c.Row]
		r.chosen = append(r.chosen, c.Row)
		r.rows[c.Row], r.cleanup[c.Row] = AccountRestoreRow{Filename: it.name, Hash: it.hash, Outcome: cleanupPending}, cleanupRowState{choice: c}
	}
	slices.Sort(r.chosen)
	r.outcomes[cleanupPending] = len(r.chosen)
	r.remaining, r.jobStatus.chosen = len(r.chosen), len(r.chosen)
	return r
}

// StartCleanup is the owner's confirmation. It returns once the items are
// backed up and the clean-up is noted; the token is spent in any case.
func (d *DebridAccounts) StartCleanup(ctx context.Context, token string) (jobStatus, error) {
	snap, r, undo, err := d.reserveCleanup(ctx, token)
	if err != nil {
		return jobStatus{}, err
	}
	permit, err := snap.preview.Use(ctx, snap.owner, token, func(ctx context.Context, o debrid.Observation, items []debrid.ObservedItem) error {
		id, err := d.backups.BeforeDelete(ctx, o, items)
		if err == nil {
			d.mu.Lock()
			r.backup = id
			d.mu.Unlock()
		}
		return err
	})
	if err != nil {
		undo()
		if errors.Is(err, debrid.ErrCleanupBackup) && !errors.Is(err, ErrAccountBackupsFull) {
			d.log.WarnContext(ctx, "The items of an account clean-up could not be backed up", "component", "admin", "provider", snap.account, "err", err)
			err = debrid.ErrCleanupBackup // whatever failed, the token is spent
		}
		return jobStatus{}, err
	}
	access, _ := RequestAccess(ctx)
	open, sent := permit.Rows(), 0
	return d.launch(r, access, undo, jobWork{
		pass: func(ctx context.Context) (goesOn time.Time, err error) {
			open, goesOn, err = d.cleanupPass(ctx, access, r, snap.preview, permit, open, &sent)
			return goesOn, err
		},
		left: func() (int, int) { return sent, len(open) },
	})
}

// reserveCleanup makes the clean-up the token confirms the job that runs, and
// its preview its own. undo takes the first back.
func (d *DebridAccounts) reserveCleanup(ctx context.Context, token string) (snap *cleanupSnapshot, r *jobRun, undo func(), err error) {
	owner, err := backupOwner(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := d.canCleanup(ctx, ""); err != nil {
		return nil, nil, nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.busy(); err != nil {
		return nil, nil, nil, err
	}
	for provider, s := range d.previews {
		chosen, ok := s.preview.Asked(owner, token)
		if !ok {
			continue
		}
		delete(d.previews, provider)
		r = newCleanupRun(s, chosen, d.backups.now())
		back := d.take(r)
		return s, r, func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			back()
		}, nil
	}
	return nil, nil, nil, debrid.ErrCleanupUnconfirmed
}

// cleanupPass asks for each open row once and returns those not decided, in the
// order they were confirmed in. An item in use holds up every row of its
// torrent and no other. Any other wait ends the pass: the next item would meet
// it too.
func (d *DebridAccounts) cleanupPass(ctx context.Context, access Access, r *jobRun, p *debrid.CleanupPreview, permit *debrid.CleanupPermit, open []debrid.CleanupChoice, sent *int) (left []debrid.CleanupChoice, goesOn time.Time, err error) {
	waits := map[string]bool{}
	for n, c := range open {
		rest := open[n+1:]
		if err := ctx.Err(); err != nil {
			return slices.Concat(left, open[n:]), goesOn, err
		}
		hash := r.rows[c.Row].Hash // never changes
		if waits[hash] {
			left = append(left, c)
			continue
		}
		remove := p.RemoveConfirmed
		if c.Ask == debrid.CleanupAskSpare {
			remove = p.RemoveDuplicate
		}
		res, err := remove(ctx, permit, c.Row)
		switch {
		case err == nil && res.Outcome == debrid.CleanupLater:
			waits[hash], left = true, append(left, c)
			if !res.Item {
				return slices.Concat(left, rest), res.After, nil
			}
			if goesOn.IsZero() || res.After.Before(goesOn) {
				goesOn = res.After
			}
			continue
		case res.Outcome == debrid.CleanupNotSent:
			return slices.Concat(left, open[n:]), goesOn, err
		}
		if res.Outcome == debrid.CleanupRemoved || res.Outcome == debrid.CleanupUnclear {
			*sent++
		}
		if err := cmp.Or(d.cleaned(ctx, access, r, c, res), err); err != nil {
			return slices.Concat(left, rest), goesOn, err
		}
	}
	return left, goesOn, nil
}

// cleaned takes in what became of an item, and leaves an entry in the audit log
// for each delete that left.
func (d *DebridAccounts) cleaned(ctx context.Context, access Access, r *jobRun, c debrid.CleanupChoice, res debrid.CleanupResult) error {
	sent := res.Outcome == debrid.CleanupRemoved || res.Outcome == debrid.CleanupUnclear
	d.mu.Lock()
	r.cleanup[c.Row] = cleanupRowState{c, res.Reasons}
	row := r.rows[c.Row]
	d.mu.Unlock()
	row.Outcome = string(res.Outcome)
	d.stepped(r, c.Row, row, sent, false)
	if !sent {
		return nil
	}
	label := "Removed a torrent from a debrid account"
	if res.Outcome == debrid.CleanupUnclear {
		label = "Asked a debrid account to remove a torrent"
	}
	// Strings always encode.
	details, _ := json.Marshal(map[string]string{"hash": row.Hash, "account": r.account, "accountId": r.provider, "outcome": row.Outcome})
	return d.tell(ctx, access, r, c.Row, auditlog.Entry{Action: auditlog.AccountCleanupAction, Label: label, Target: row.Filename, Details: details})
}

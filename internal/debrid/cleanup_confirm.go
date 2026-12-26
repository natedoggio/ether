package debrid

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// Nothing is removed from an account without the owner's confirmation of
// exactly these rows. The owner chooses rows of a preview and says what is
// asked of each. Confirm answers with a token for that choice, and sending it
// back is the confirmation: Use takes the token, has the chosen items backed
// up, and only then gives out the permit that both ways to remove an item
// need. No caller can make one, so none can go round it.
//
// Switching the clean-up off ends all of it for good: preview, token and permit
// are void also when it is on again.

const (
	// cleanupPreviewLife is how long rows can be chosen from a preview.
	cleanupPreviewLife = 15 * time.Minute
	// cleanupConfirmLife is how long a token can be sent back, while its preview
	// is good.
	cleanupConfirmLife = 5 * time.Minute
	// cleanupPermitLife ends a clean-up that waits, long after its rows were
	// confirmed. What is left has to be confirmed again.
	cleanupPermitLife = 2 * time.Hour
	// CleanupChoiceMax is how many rows one confirmation covers, and one backup before a
	// removal holds. Whoever chose more goes on with the next ones after these.
	CleanupChoiceMax = 50
)

var (
	// ErrCleanupPreview: the preview is too old, a confirmation of it was used,
	// or the clean-up was switched off since.
	ErrCleanupPreview = errors.New("debrid: the preview of the account has expired or was used")
	// ErrCleanupChoice refuses a choice of rows that cannot be confirmed. A
	// CleanupChoiceError says which rows and why.
	ErrCleanupChoice = errors.New("debrid: these rows cannot be removed as asked")
	// ErrCleanupUnconfirmed: the owner did not confirm this removal, or too
	// long ago.
	ErrCleanupUnconfirmed = errors.New("debrid: the removal is not confirmed")
	// ErrCleanupBackup: the items could not be backed up, so none is removed.
	ErrCleanupBackup = errors.New("debrid: the items could not be backed up")
)

// CleanupAsk is what the owner asks of a row.
type CleanupAsk string

const (
	CleanupAskRemove CleanupAsk = "remove"
	// CleanupAskSpare: a spare copy, as long as one that stays is there.
	CleanupAskSpare CleanupAsk = "spare"
	// CleanupAskLast is CleanupAskRemove where the choice leaves no copy of the
	// torrent. While another one is to stay it is refused, since nobody would ask
	// at the removal whether that one is still there. Where copies can have different
	// files (Real-Debrid) it is taken: the other one may lack some of this one's.
	CleanupAskLast CleanupAsk = "last"
)

// CleanupChoice is a row of the preview the owner chose.
type CleanupChoice struct {
	Row int
	Ask CleanupAsk
	// Used: the row may go although it was used before. It is said of a row the
	// preview shows as such (OnlyUsed), never in advance. No other reason can be
	// set aside.
	Used bool
}

// CleanupRefused is a chosen row that cannot be removed as asked.
type CleanupRefused struct {
	Row int
	// Reasons keep the item. CleanupUsedBefore and CleanupKeptBefore, with nothing else,
	// need CleanupChoice.Used, and CleanupStays says that the row is no spare copy.
	Reasons []CleanupReason
	// LastCopy: nothing would be left of the torrent, and no row of it says
	// CleanupAskLast.
	LastCopy bool
	// NotLast: CleanupAskLast was said although another copy stays.
	NotLast bool
	// NotUsed: CleanupChoice.Used was said of a row that nothing shows as used.
	NotUsed bool
}

type CleanupChoiceError struct{ Rows []CleanupRefused }

func (e *CleanupChoiceError) Error() string {
	return fmt.Sprintf("%v: %d of them", ErrCleanupChoice, len(e.Rows))
}

func (e *CleanupChoiceError) Unwrap() error { return ErrCleanupChoice }

// cleanupAsked is a confirmation the owner was asked for and has not sent back.
type cleanupAsked struct {
	token   string
	owner   int64
	rows    []CleanupChoice // in the order they are removed
	expires time.Time
}

// CleanupPermit allows the removal of the rows one confirmation named, each as
// it was asked for.
type CleanupPermit struct {
	preview *CleanupPreview
	order   []CleanupChoice
	rows    map[int]CleanupChoice
	until   time.Time
}

// Rows are the confirmed rows, in the order they are to be removed: a torrent's
// last copy after its others.
func (c *CleanupPermit) Rows() []CleanupChoice { return slices.Clone(c.order) }

func (c *CleanupPermit) asks(p *CleanupPreview, row int, ask CleanupAsk) bool {
	if c == nil || p == nil || c.preview != p {
		return false
	}
	asked, ok := c.rows[row]
	return ok && asked.Ask == ask
}

// Expires is until when rows of the preview can be chosen.
func (p *CleanupPreview) Expires() time.Time { return p.expires }

// Over reports that no row of the preview can be chosen any more.
func (p *CleanupPreview) Over(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.over(now)
}

func (p *CleanupPreview) over(now time.Time) bool {
	return p.used || !now.Before(p.expires) || !p.sameTurn()
}

// sameTurn reports that the clean-up was not switched off since the preview.
func (p *CleanupPreview) sameTurn() bool {
	return p.replaced != nil || p.turn == p.service.cleanupTurn.Load()
}

// Confirm takes the owner's choice and gives the token that confirms it, and
// until when it is good. A row that cannot be removed as asked refuses the
// whole choice, with the reasons of every such row. A new choice ends the
// confirmation before it. Nothing is sent to the provider.
func (p *CleanupPreview) Confirm(ctx context.Context, owner int64, chosen []CleanupChoice) (token string, expires time.Time, err error) {
	s := p.service
	if err := s.cleanupReady(ctx); err != nil {
		return "", time.Time{}, err
	}
	now := s.now()
	if p.Over(now) {
		return "", time.Time{}, ErrCleanupPreview
	}
	rows, err := p.choose(chosen)
	if err != nil {
		return "", time.Time{}, err
	}
	asked := &cleanupAsked{token: rand.Text(), owner: owner, rows: rows, expires: now.Add(cleanupConfirmLife)}
	if p.expires.Before(asked.expires) {
		asked.expires = p.expires
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.over(now) {
		return "", time.Time{}, ErrCleanupPreview
	}
	p.asked = asked
	return asked.token, asked.expires, nil
}

// Asked are the rows that sending the token back now would confirm.
func (p *CleanupPreview) Asked(owner int64, token string) ([]CleanupChoice, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.confirms(owner, token, p.service.now()) {
		return nil, false
	}
	return slices.Clone(p.asked.rows), true
}

func (p *CleanupPreview) confirms(owner int64, token string, now time.Time) bool {
	return p.asked != nil && !p.over(now) && token != "" && p.asked.token == token && p.asked.owner == owner && now.Before(p.asked.expires)
}

// choose checks a choice against what the preview showed, and orders it.
func (p *CleanupPreview) choose(chosen []CleanupChoice) ([]CleanupChoice, error) {
	if len(chosen) == 0 || len(chosen) > CleanupChoiceMax {
		return nil, ErrCleanupChoice
	}
	seen := map[int]bool{}
	for _, c := range chosen {
		if c.Row < 0 || c.Row >= len(p.uses) || seen[c.Row] || c.Ask != CleanupAskRemove && c.Ask != CleanupAskSpare && c.Ask != CleanupAskLast {
			return nil, ErrCleanupChoice
		}
		seen[c.Row] = true
	}
	// A torrent's last copy goes after its others, whatever the order chosen.
	rows := slices.Clone(chosen)
	slices.SortStableFunc(rows, func(a, b CleanupChoice) int {
		last := map[bool]int{true: 1}
		return last[a.Ask == CleanupAskLast] - last[b.Ask == CleanupAskLast]
	})
	order := make([]int, len(rows))
	for i, c := range rows {
		order[i] = c.Row
	}
	gone, spare, copies := map[int]bool{}, map[int]bool{}, map[int]bool{}
	for _, i := range p.LastCopies(order) {
		gone[i] = true
	}
	for _, c := range p.Duplicates() {
		for _, i := range c.Rows {
			copies[i], spare[i] = true, i != c.Stays
		}
	}
	stays, differ := p.CopyStays(rows), keepSelects(p.reading.Kind)
	var refused []CleanupRefused
	for i, c := range rows {
		no := CleanupRefused{Row: c.Row, LastCopy: copies[c.Row] && gone[c.Row] && c.Ask != CleanupAskLast, NotLast: c.Ask == CleanupAskLast && stays[i] && !differ, NotUsed: c.Used && !p.uses[c.Row].OnlyUsed()}
		if use := p.uses[c.Row]; use.Protected() && !(c.Used && use.OnlyUsed()) {
			no.Reasons = slices.Clone(use.Reasons)
		}
		if c.Ask == CleanupAskSpare && !spare[c.Row] {
			no.Reasons = append(no.Reasons, CleanupStays)
		}
		if no.LastCopy || no.NotLast || no.NotUsed || len(no.Reasons) > 0 {
			refused = append(refused, no)
		}
	}
	if len(refused) > 0 {
		return nil, &CleanupChoiceError{refused}
	}
	return rows, nil
}

// Use is the owner's confirmation: it takes the token, which is used up
// whatever happens next, has backup store the chosen items, and returns the
// permit to remove them. Without a backup there is none.
func (p *CleanupPreview) Use(ctx context.Context, owner int64, token string, backup func(context.Context, Observation, []ObservedItem) error) (*CleanupPermit, error) {
	if p == nil || p.service == nil || token == "" || backup == nil {
		return nil, ErrCleanupUnconfirmed
	}
	s := p.service
	if err := s.cleanupReady(ctx); err != nil {
		return nil, err
	}
	now := s.now()
	p.mu.Lock()
	asked, good := p.asked, p.confirms(owner, token, now)
	if good {
		p.asked, p.used = nil, true
	}
	p.mu.Unlock()
	if !good {
		return nil, ErrCleanupUnconfirmed
	}
	permit := &CleanupPermit{preview: p, order: asked.rows, rows: map[int]CleanupChoice{}, until: now.Add(cleanupPermitLife)}
	items := make([]ObservedItem, len(asked.rows))
	for i, c := range asked.rows {
		permit.rows[c.Row], items[i] = c, p.reading.Rows[c.Row]
	}
	shown := p.reading // a copy: what was confirmed is nobody's to change
	shown.Rows, shown.Display = slices.Clone(shown.Rows), maps.Clone(shown.Display)
	if err := backup(ctx, shown, items); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCleanupBackup, err)
	}
	return permit, nil
}

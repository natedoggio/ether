package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	// ErrBusy refuses an owner action while the title's job is queued or
	// running, or an add of the title is still open: that work settles first.
	ErrBusy = errors.New("keep: the title is busy")
	// ErrNotEligible refuses Retry when the title has no wait a retry changes.
	ErrNotEligible = errors.New("keep: nothing to retry")
)

// Action is an owner action on one kept title's job.
type Action string

const (
	ActionRetry  Action = "retry"  // run a timed wait again now
	ActionSearch Action = "search" // search again, whatever the title waits on
)

// Retryable reports whether Retry may replace j: a timed wait. A passive
// wait (evidence or a permanent park) changes only with fresh evidence or a
// Search.
func Retryable(j Job) bool { return j.Status == JobParked && j.Park == "" }

// Found reports a waiting job for which settlement recorded an eligible
// release that its add did not put on an account (Job.Found).
func Found(j Job) bool { return j.Status == JobParked && j.Outcome == JobWaiting && j.Found }

// HiddenName stands in for a release name that is not safe to show.
const HiddenName = "Release name hidden"

// unsafeName fails closed on what could carry a link, a credential or a
// hash: "//", "@", a query ("?" or "&" before an "="), a magnet or torrent
// URN, a 40-hex run or a whole upper-case base32 run.
var unsafeName = regexp.MustCompile(`//|@|[?&].*=|(?i:magnet:|urn:btih:|[0-9a-f]{40})|\b[A-Z2-7]{32}\b`)

// SafeName is an upstream release name as an owner response may carry it:
// a name unsafeName matches, with a control character or of more than 512
// bytes is replaced by HiddenName. A rare ordinary name may be hidden too.
func SafeName(name string) string {
	if len(name) > 512 || unsafeName.MatchString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return HiddenName
	}
	return name
}

// ShownName is SafeName(name) and whether it hides the name, so a client
// can tell a hidden name without matching the English HiddenName text.
// A stored name that is already HiddenName reads as hidden.
func ShownName(name string) (string, bool) {
	shown := SafeName(name)
	return shown, shown == HiddenName
}

// Act replaces the title's current job with a new job in a batch of its
// own and returns that batch. It refuses with ErrBusy while a job is queued
// or running or any add of the title is open, and never edits a job row
// except through SupersedeJob. Search needs no job to replace.
func (s Service) Act(ctx context.Context, p Principal, key core.RatingKey, a Action) (string, error) {
	if !p.allows("sources.manage") {
		return "", ErrForbidden
	}
	if a != ActionRetry && a != ActionSearch {
		return "", errors.New("keep: unknown action")
	}
	var next Job
	err := s.Store.tx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		k, err := st.Find(ctx, key, ScopeTitle, AutoSlot)
		if err != nil {
			return err
		}
		if _, err := lockKeep(ctx, tx, k.ID); err != nil {
			return err
		}
		if open, err := st.TitleDispatches(ctx, k.ID, key); err != nil || len(open) > 0 {
			return cmp.Or(err, ErrBusy)
		}
		cur, err := activeJob(ctx, tx, k.ID, key)
		if err == nil && cur.Status != JobParked {
			return ErrBusy
		}
		if a == ActionSearch && (err == nil || errors.Is(err, ErrNotFound)) {
			// Search never drops a pick, waiting or failed: ClearPick does.
			if _, picked, perr := st.latestPick(ctx, k.ID, key); perr != nil || picked {
				return cmp.Or(perr, ErrPicked)
			}
		}
		var current bool // cur is a pick of the current binding (latestPick)
		if err == nil && a == ActionRetry && cur.Reason == ReasonPicked {
			last, picked, perr := st.latestPick(ctx, k.ID, key)
			if perr != nil {
				return perr
			}
			current = picked && last.ID == cur.ID
		}
		switch {
		case err == nil && a == ActionRetry && !Retryable(cur):
			return ErrNotEligible
		case current:
			// Retry keeps the exact release; only its probe cursor is dropped.
			p, _ := ParsePick(cur.ResumeRelease)
			next, err = st.supersede(ctx, cur, Job{Kind: JobRetry, Batch: rand.Text(), Reason: ReasonPicked, ResumeRelease: p.Encode()})
		case err == nil:
			next, err = st.SupersedeJob(ctx, cur, JobRetry)
		case errors.Is(err, ErrNotFound) && a == ActionRetry:
			return ErrNotEligible
		case errors.Is(err, ErrNotFound):
			next, err = st.AddJob(ctx, Job{KeepID: k.ID, TitleKey: key, Kind: JobRetry, Batch: rand.Text()})
		}
		return err
	})
	if err != nil {
		return "", err
	}
	// In a caller's transaction nothing is committed yet: the caller calls
	// Changed after its commit (WithTx), so its evidence is not applied early.
	if _, inTx := s.Store.db.(*sql.Tx); !inTx {
		s.Store.Changed(ctx)
	}
	return next.Batch, nil
}

// UnkeepTitle removes the caller's own reason from the film or episode keep
// and reports whether another reason still keeps it. ErrNotFound when the
// caller had none.
func (s Service) UnkeepTitle(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	k, err := s.Store.Find(ctx, key, ScopeTitle, AutoSlot)
	if err != nil {
		return false, err
	}
	removed, deleted, err := s.Store.removeReason(ctx, k.ID, p.reason())
	if err == nil && !deleted {
		err = ErrNotFound
	}
	return !removed, err
}

// Title reads the keep of one film or episode as Page reads it, in one
// snapshot.
func (s Service) Title(ctx context.Context, p Principal, key core.RatingKey, e Evidence) (Page, error) {
	if !p.allows("sources.view") {
		return Page{}, ErrForbidden
	}
	var page Page
	err := s.Store.snapshot(ctx, func(st *Store) error {
		k, err := st.Find(ctx, key, ScopeTitle, AutoSlot)
		if err == nil {
			err = st.readPage(ctx, &page, k.ID-1, 1, e)
		}
		if err == nil && (len(page.Keeps) != 1 || page.Keeps[0].ID != k.ID) {
			err = ErrNotFound
		}
		return err
	})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// Attention reads up to n titles that warn (a job, or a hand pick that did
// not open), after (after, title), as AttentionPage reads them with their
// batches, under their keeps with the keeps' settings and reasons, in one
// snapshot.
func (s Service) Attention(ctx context.Context, p Principal, after int64, title core.RatingKey, n int, e Evidence) (Page, error) {
	if !p.allows("sources.view") {
		return Page{}, ErrForbidden
	}
	var page Page
	err := s.Store.snapshot(ctx, func(st *Store) error {
		rows, batches, err := st.attentionPage(ctx, after, title, n, e)
		if err != nil || len(rows) == 0 {
			return err
		}
		ids := []any{rows[0].KeepID}
		for _, row := range rows {
			if ids[len(ids)-1] != any(row.KeepID) {
				ids = append(ids, row.KeepID)
			}
		}
		in := ` IN (?` + strings.Repeat(`,?`, len(ids)-1) + `)`
		err = st.each(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE id`+in+` ORDER BY id`, func(rows *sql.Rows) error {
			k, err := scanKeep(rows)
			page.Keeps = append(page.Keeps, Entry{Keep: k})
			return err
		}, ids...)
		if err == nil {
			err = page.attach(rows)
		}
		if err == nil {
			page.Batches, err = batches, st.readReasons(ctx, &page, in, ids...)
		}
		return err
	})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// Mine reports whether p has a reason among reasons and whether any other
// reason keeps the title.
func (p Principal) Mine(reasons []Reason) (mine, others bool) {
	for _, r := range reasons {
		mine, others = mine || r == p.reason(), others || r != p.reason()
	}
	return mine, others
}

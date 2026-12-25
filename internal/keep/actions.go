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
	// ErrNotEligible refuses Retry when the title has no wait a retry changes,
	// and any search or Pick of an episode only a show keeps and the show
	// does not want (wanted): to keep it is the person's to say first.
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
// hash: "//", "@", a query ("?" or "&" before an "="), a value given to a
// credential's word (key, token or apikey, standing by itself), a magnet or
// torrent URN, a 40-hex run or a whole upper-case base32 run.
var unsafeName = regexp.MustCompile(`//|@|[?&].*=|(?i:(?:^|[^\pL\pN])(?:key|pass|token|secret|auth|sig|sid|cookie|apikey|passkey|authkey|rsskey|torrentpass|accesstoken|password|passwd)=|magnet:|urn:btih:|[0-9a-f]{40})|\b[A-Z2-7]{32}\b`)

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
// or running or any add of the title is open (a Search replaces a season's job,
// and an upgrade nobody pressed for, also while that is queued or running), and never edits a job row except
// through SupersedeJob. Only a Retry of a job stopped at the file
// selection of its own open add goes on with that job (retryStop). Search needs no job to replace.
// Of a title that has its copy it looks for a better one, or says why not (startUpgrade).
// Of one in several versions it is for each that wants it (actOnVersions).
func (s Service) Act(ctx context.Context, p Principal, key core.RatingKey, a Action) (string, error) {
	if !p.allows("sources.manage") {
		return "", ErrForbidden
	}
	if a != ActionRetry && a != ActionSearch {
		return "", errors.New("keep: unknown action")
	}
	var now Story
	var ask upgradeAsk
	if a == ActionSearch {
		ask = s.askUpgrade(ctx, key)
		at, _, err := s.episodeAt(ctx, key)
		if err != nil {
			return "", err
		}
		now = at.Story
	}
	var next Job
	err := s.Store.personTx(ctx, func(tx *sql.Tx) (err error) {
		next, err = s.actIn(ctx, tx, key, a, now, ask, p.ID)
		return err
	})
	if err != nil {
		return "", s.refused(key, err)
	}
	// In a caller's transaction nothing is committed yet: the caller calls
	// Changed after its commit (WithTx), so its evidence is not applied early.
	if _, inTx := s.Store.db.(*sql.Tx); !inTx {
		s.Store.Changed(ctx)
	}
	return next.Batch, nil
}

// actIn is Act in a transaction, for the title at key in all its versions. now is the
// episode that the catalogue has there, and ask what was read for an upgrade
// (askUpgrade), both for a Search. It returns the first job that it began.
func (s Service) actIn(ctx context.Context, tx *sql.Tx, key core.RatingKey, a Action, now Story, ask upgradeAsk, by int64) (next Job, err error) {
	st := s.Store.WithTx(tx)
	k, err := st.lockTitle(ctx, key, ScopeTitle)
	if err != nil {
		return Job{}, err
	}
	if err := s.profileGone(k); err != nil && !k.Several {
		return Job{}, err
	}
	if k.Several {
		next, err = s.actOnVersions(ctx, tx, st, k, a, now, ask)
	} else if err = st.eligible(ctx, k.ID); err == nil {
		next, err = st.act(ctx, tx, k, a, now, &ask, rand.Text())
	}
	if err == nil && a == ActionSearch && next.Kind != JobUpgrade { // it has the copy of its episode
		err = st.searchAnew(ctx, k.ID, key, now, by)
	}
	return next, err
}

// act is Act for the row k, which is locked. ask is nil for a Search that is for the copy
// k misses, and never for a better one.
func (st *Store) act(ctx context.Context, tx *sql.Tx, k Keep, a Action, now Story, ask *upgradeAsk, batch string) (Job, error) {
	open, err := st.TitleDispatches(ctx, k.ID, k.TitleKey)
	if err != nil {
		return Job{}, err
	}
	cur, err := activeJob(ctx, tx, k.ID, k.TitleKey)
	if err == nil && a == ActionRetry && cur.Kind == JobUpgrade {
		return Job{}, ErrNotEligible // the title waits for nothing
	}
	if err == nil && a == ActionRetry && len(open) == 1 && open[0].JobID == cur.ID && retriesStop(cur) {
		return st.retryStop(ctx, cur, open[0])
	}
	if len(open) > 0 {
		if err == nil && a == ActionRetry && cur.Status == JobParked && cur.SelectionStop == StopBlocked {
			return Job{}, ErrNotEligible // until the block ends, at the job's time
		}
		return Job{}, ErrBusy
	}
	repairs := cur.Kind == JobPutBack // nobody pressed for it
	if err == nil && cur.Status != JobParked && !repairs && (a != ActionSearch || cur.Kind != JobSeason && !cur.Automatic()) {
		return Job{}, ErrBusy
	}
	if a == ActionSearch && (err == nil || errors.Is(err, ErrNotFound)) {
		// Search never drops a pick, waiting or failed: ClearPick does.
		if _, picked, perr := st.latestPick(ctx, k.ID, k.TitleKey); perr != nil || picked {
			return Job{}, cmp.Or(perr, ErrPicked)
		}
		if ask != nil {
			replaces := &cur
			if err != nil {
				replaces = nil
			}
			job, made, uerr := st.startUpgrade(ctx, k, k.TitleKey, now, replaces, *ask, Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobUpgrade, Batch: batch})
			if uerr != nil || made {
				return job, uerr
			}
		}
	}
	var current bool // cur is a pick of the current binding (latestPick)
	if err == nil && a == ActionRetry && cur.Reason == ReasonPicked {
		last, picked, perr := st.latestPick(ctx, k.ID, k.TitleKey)
		if perr != nil {
			return Job{}, perr
		}
		current = picked && last.ID == cur.ID
	}
	switch {
	case err == nil && a == ActionRetry && !repairs && !Retryable(cur):
		return Job{}, ErrNotEligible
	case current:
		// Retry keeps the exact release; only its probe cursor is dropped.
		p, _ := ParsePick(cur.ResumeRelease)
		return st.supersede(ctx, cur, Job{Kind: JobRetry, Batch: batch, Reason: ReasonPicked, ResumeRelease: p.Encode()})
	case err == nil:
		return st.supersede(ctx, cur, Job{Kind: JobRetry, Batch: batch})
	case errors.Is(err, ErrNotFound) && a == ActionRetry:
		return Job{}, ErrNotEligible
	case errors.Is(err, ErrNotFound):
		return st.AddJob(ctx, Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobRetry, Batch: batch})
	}
	return Job{}, err
}

// actOnVersions is Act for a title in several versions, by its first row k. A Search is
// for all of them that miss a copy, in one batch; if none does it looks for a better copy
// of the first that stands, as in a title with one version. What one version refuses, for
// it is at work, its profile is gone or a pick has the say, is the answer only if no other
// goes on. But a title whose key is another episode's now is given up in all versions at
// once: that waits until none is at work.
func (s Service) actOnVersions(ctx context.Context, tx *sql.Tx, st *Store, k Keep, a Action, now Story, ask upgradeAsk) (next Job, err error) {
	rows, err := st.lockVersionRows(ctx, k.ID)
	if err != nil {
		return Job{}, err
	}
	better := &ask
	if a == ActionSearch {
		givenUp, err := st.givenUp(ctx, tx, k, rows, now)
		if err != nil {
			return Job{}, err
		}
		var missing []Keep
		for _, r := range rows {
			if givenUp { // a copy it has is of the episode before
				missing = append(missing, r)
				continue
			}
			switch err := st.replaceable(ctx, r.ID, r.TitleKey); {
			case errors.Is(err, errNoCopy):
				missing = append(missing, r)
			case err != nil && !errors.Is(err, ErrAccountFrozen):
				return Job{}, err
			}
		}
		if len(missing) > 0 {
			rows, better = missing, nil
		} else {
			rows = rows[:min(1, len(rows))]
		}
	}
	batch, refused := rand.Text(), ErrNotEligible
	for i, r := range rows {
		err := cmp.Or(s.profileGone(r), st.eligible(ctx, r.ID))
		var j Job
		if err == nil {
			j, err = st.act(ctx, tx, r, a, now, better, batch)
		}
		switch {
		case err == nil && next.ID == 0:
			next = j
		case err == nil:
		case errors.Is(err, ErrBusy), errors.Is(err, ErrNotEligible), errors.Is(err, ErrPicked), errors.Is(err, ErrProfileGone), len(rows) == 1:
			if i == 0 {
				refused = err
			}
		default:
			return Job{}, err
		}
	}
	if next.ID == 0 {
		return Job{}, refused
	}
	return next, nil
}

// givenUp reports whether the title k, whose versions have these rows, is given up to the
// episode that its key is now (asks). That goes for all of them at once: it is ErrBusy
// while one is at work for the one before.
func (s *Store) givenUp(ctx context.Context, tx *sql.Tx, k Keep, rows []Keep, now Story) (bool, error) {
	_, givenUp, err := s.asks(ctx, k.ID, k.TitleKey, now)
	if err != nil || !givenUp {
		return false, err
	}
	for _, r := range rows {
		if busy, err := s.busy(ctx, tx, r); err != nil || busy {
			return false, cmp.Or(err, ErrBusy)
		}
	}
	return true, nil
}

// busy reports whether something is at work for a row, or an add of it is open.
func (s *Store) busy(ctx context.Context, tx *sql.Tx, k Keep) (bool, error) {
	open, err := s.TitleDispatches(ctx, k.ID, k.TitleKey)
	if err != nil || len(open) > 0 {
		return true, err
	}
	j, err := activeJob(ctx, tx, k.ID, k.TitleKey)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && j.Status == JobRunning, err
}

// retriesStop reports a job that a Retry wakes although its add is open:
// stopped at the file selection by the account, or until a time. Not while
// the provider blocks the file: asking again cannot change that and would
// spend the last selection.
func retriesStop(j Job) bool {
	rule, _ := StopRuleOf(j.SelectionStop)
	return rule == StopOnAccount && j.Status == JobParked || rule == StopRepeats && j.SelectionStop != StopBlocked && Retryable(j)
}

// OffersRetry reports whether a Retry of j, once it waits, can change
// something: a timed wait, unless adds are off or the provider blocks the
// file, and an account that refused the file selection. While an add of the
// title is open (addOpen) only a stop that a Retry ends is offered one: Act
// answers busy to any other.
func OffersRetry(j Job, addOpen bool) bool {
	return retriesStop(j) || !addOpen && Retryable(j) && j.Outcome != JobAddsOff && j.SelectionStop != StopBlocked
}

// retryStop takes the selection stop off j and has its open add d read as
// soon as a reading can tell what became of its last selection. That
// reading hands the selection back to j, or ends the add when none is left
// (SettleDispatch). j stays: a new job could not go on with its add.
func (s *Store) retryStop(ctx context.Context, j Job, d Dispatch) (Job, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return Job{}, err
	}
	read := d.UpdatedAt.Add(DispatchSendBound + DispatchReadAfter)
	if read.Before(at) {
		read = at
	}
	if d.ReadAt.Before(read) {
		read = d.ReadAt
	}
	j.SetSelectionStop("")
	j.Park, j.WaitUntil = "", read
	if j, err = s.UpdateJob(ctx, j); err != nil {
		return Job{}, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE keep_dispatches SET read_at=? WHERE dispatch_id=?`, ms(read), d.ID)
	return j, err
}

// episodeAt is the episode the catalogue has at key, with its show; without a
// story if it does not say. A catalogue that cannot be read is an error, not
// an episode that is not known. linked says that the key leads to another title
// since a match: what is kept at such a key stays as it is.
func (s Service) episodeAt(ctx context.Context, key core.RatingKey) (at CatalogueStory, linked bool, err error) {
	if at.Show = showOf(key, at, false); s.StoredTitle == nil || key.Kind() != core.KindEpisode {
		return at, false, nil
	}
	if key.Allocated() {
		shows, err := s.Store.givenTo(ctx, []core.RatingKey{key})
		if err != nil {
			return at, false, err
		}
		at.Show = shows[key]
	}
	t, err := s.StoredTitle(ctx, key)
	switch {
	case errors.Is(err, core.ErrNotFound) || err == nil && t == nil:
		return at, false, nil
	case err != nil:
		return at, false, err
	case t.Key != key:
		return at, true, nil
	}
	at.Show = cmp.Or(t.ShowKey, at.Show)
	at.Story = StoryOf(t)
	return at, false, nil
}

// refused passes err on, and has the show of a title that is kept for another
// episode compared at once.
func (s Service) refused(key core.RatingKey, err error) error {
	if errors.Is(err, ErrRenumbered) && s.Compare != nil {
		s.Compare(key)
	}
	return err
}

// UnkeepTitle removes the caller's own reason from the film or episode keep
// and reports whether another reason still keeps it. ErrNotFound when the
// caller had none.
func (s Service) UnkeepTitle(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	return s.unkeep(ctx, p, key, ScopeTitle)
}

func (s Service) unkeep(ctx context.Context, p Principal, key core.RatingKey, scope Scope) (stillKept bool, err error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	k, err := s.Store.Find(ctx, key, scope, AutoSlot)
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
// snapshot. The episodes only a show keeps are one entry, the show's.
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
		ids := make([]any, len(rows))
		for i, row := range rows {
			ids[i] = row.Keep
		}
		in := ` IN (?` + strings.Repeat(`,?`, len(ids)-1) + `)`
		err = st.each(ctx, `SELECT `+keepColumns+` FROM keep_titles WHERE id`+in+` ORDER BY id`, func(rows *sql.Rows) error {
			k, err := scanKeep(rows)
			page.Keeps = append(page.Keeps, Entry{Keep: k})
			return err
		}, ids...)
		if err == nil && len(page.Keeps) != len(rows) {
			err = ErrStale
		}
		if err == nil {
			for i, row := range rows {
				page.Keeps[i].Rows, page.Keeps[i].Warnings = []TitleRow{row.TitleRow}, row.Warnings
			}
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
// reason but a show's (ShowOf) keeps the title.
func (p Principal) Mine(reasons []Reason) (mine, others bool) {
	for _, r := range reasons {
		mine, others = mine || r == p.reason(), others || r != p.reason() && r.Reason != ReasonMonitor
	}
	return mine, others
}

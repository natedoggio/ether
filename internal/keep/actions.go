package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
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
// Of one in several versions it does so for each (actOnVersions).
func (s Service) Act(ctx context.Context, p Principal, key core.RatingKey, a Action) (string, error) {
	if !p.allows("sources.manage") {
		return "", ErrForbidden
	}
	if a != ActionRetry && a != ActionSearch {
		return "", errors.New("keep: unknown action")
	}
	var ask searchAsk
	if a == ActionSearch {
		var err error
		if ask, err = s.askSearch(ctx, key); err != nil {
			return "", err
		}
	}
	var next Job
	err := s.Store.personTx(ctx, func(tx *sql.Tx) (err error) {
		next, err = s.actIn(ctx, tx, key, a, ask, p.ID)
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

// searchAsk is what a Search of a title reads before its transaction (askSearch): the
// episode that the catalogue has at its key, and what an upgrade of its copies asks.
type searchAsk struct {
	now    Story
	better map[int64]upgradeAsk // by the rows of the title that are pressed
	// list: the title has its turn in a list of titles that are searched for, and nobody
	// pressed for it alone. It is the same Search, with two differences. A copy at its
	// profile's target stays (ErrReached), and a title that waits because nothing was
	// found goes on with the count of that.
	list bool
	// missing: it is only for the copies that the title misses. One that misses none is
	// passed over (errCopied).
	missing bool
	// since is when that list began: a job that it made is not made again if nothing was
	// tried with it, for then no source had answered.
	since time.Time
	// answer is what a search has found already that is better than the copy: the upgrade
	// goes by that and asks nobody. Without a copy to replace there is none (ErrChanged).
	answer []Pick
}

// askSearch reads that for the title at key. It asks no provider.
func (s Service) askSearch(ctx context.Context, key core.RatingKey) (searchAsk, error) {
	better, err := s.askUpgrade(ctx, key)
	if err != nil {
		return searchAsk{}, err
	}
	at, _, err := s.episodeAt(ctx, key)
	return searchAsk{now: at.Story, better: better}, err
}

// errCopied passes over a title in a list that is only for what misses a copy.
var errCopied = errors.New("keep: the title misses no copy")

const (
	// listBatch begins the batches of the jobs that a list of titles made (Job.OfList).
	listBatch = "list-"
	// pressBatch begins those of the jobs that a person made by keeping a title in one more
	// version: somebody waits for it, whoever wants the title itself (Job.Unattended). No
	// other batch has a small letter.
	pressBatch = "press-"
)

// ofListSQL is Job.OfList for the job j.
const ofListSQL = `substr(j.batch,1,5)='` + listBatch + `'`

// batch is a new one for what this Search begins.
func (a searchAsk) batch() string {
	if a.list {
		return listBatch + rand.Text()
	}
	return rand.Text()
}

// OfList reports whether the job was made for a title that had its turn in a list of
// titles.
func (j Job) OfList() bool { return strings.HasPrefix(j.Batch, listBatch) }

// ofListSince reports whether the list that began at that time made the job.
func (j Job) ofListSince(began time.Time) bool { return j.OfList() && !j.CreatedAt.Before(began) }

// untried reports whether j waits for a release alone, with nothing of a try to forget.
func (j Job) untried() bool {
	_, fed := j.Fed()
	return j.Status == JobParked && j.Kind == JobRetry && j.Reason == "" && j.Park == "" && j.Adds == 0 && j.Tried == 0 && len(j.Attempts) == 0 && !fed
}

// dueAgain has the waiting job j search now. The caller has its title locked.
func (s *Store) dueAgain(ctx context.Context, j Job) (Job, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return Job{}, err
	}
	err = changed(s.db.ExecContext(ctx, `UPDATE keep_jobs SET wait_until=0,retry_at=0,due_at=0,resume_release=?,`+releaseBinding+`revision=revision+1,updated_at=? WHERE id=? AND revision=? AND status='waiting'`, OnlyWaits(j.ResumeRelease), ms(at), j.ID, j.Revision))
	j.Revision, j.WaitUntil, j.RetryAt, j.ResumeRelease = j.Revision+1, time.Time{}, time.Time{}, OnlyWaits(j.ResumeRelease)
	return j, err
}

// actIn is Act in a transaction, for the title at key in all its versions. ask is what
// was read for a Search. It returns the first job that it began.
func (s Service) actIn(ctx context.Context, tx *sql.Tx, key core.RatingKey, a Action, ask searchAsk, by int64) (next Job, err error) {
	st := s.Store.WithTx(tx)
	k, err := st.lockTitle(ctx, key, ScopeTitle)
	if err != nil {
		return Job{}, err
	}
	if err := s.profileGone(k); err != nil && !k.Several {
		return Job{}, err
	}
	if k.Several {
		rows, err := st.lockVersionRows(ctx, k.ID)
		if err != nil || len(rows) == 0 && s.version == "" {
			return Job{}, cmp.Or(err, ErrNotEligible)
		}
		pressed, err := ofVersion(rows, s.version)
		if err != nil {
			return Job{}, err
		}
		k = pressed[0]
		if next, err = s.actOnVersions(ctx, tx, st, rows, pressed, a, ask); err != nil {
			return Job{}, err
		}
	} else if _, err = ofVersion([]Keep{k}, s.version); err != nil {
		return Job{}, err
	} else if err = st.eligible(ctx, k.ID); err == nil && ask.missing {
		if err = st.replaceable(ctx, k.ID, k.TitleKey); err == nil || errors.Is(err, ErrAccountFrozen) || errors.Is(err, errUnsure) {
			return Job{}, errCopied
		} else if !errors.Is(err, errNoCopy) {
			return Job{}, err
		}
		next, err = st.act(ctx, tx, k, a, ask, false, ask.batch())
	} else if err == nil {
		next, err = st.act(ctx, tx, k, a, ask, true, ask.batch())
	}
	if err == nil && a == ActionSearch && next.Kind != JobUpgrade { // it has the copy of its episode
		err = st.searchAnew(ctx, k.ID, key, ask.now, by)
	}
	return next, err
}

// act is Act for the row k, which is locked. Without better a Search is for the copy that
// k misses, and never for a better one.
func (st *Store) act(ctx context.Context, tx *sql.Tx, k Keep, a Action, ask searchAsk, better bool, batch string) (Job, error) {
	open, err := st.TitleDispatches(ctx, k.ID, k.TitleKey)
	if err != nil {
		return Job{}, err
	}
	cur, err := st.activeJob(ctx, tx, k.ID, k.TitleKey)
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
	if err == nil && cur.Status != JobParked && !repairs && (a != ActionSearch || !cur.givesWay() && (ask.list || !cur.triesListed())) {
		return Job{}, ErrBusy
	}
	if a == ActionSearch && (err == nil || errors.Is(err, ErrNotFound)) {
		if ask.list { // nobody pressed for this title: a copy that is not sure is one
			if open, err := st.importingKeep(ctx, k.ID); err != nil || open {
				return Job{}, cmp.Or(err, ErrBusy)
			}
			if uerr := st.replaceable(ctx, k.ID, k.TitleKey); errors.Is(uerr, errUnsure) {
				return Job{}, errCopied
			}
		}
		// Search never drops a pick, waiting or failed: ClearPick does.
		if _, picked, perr := st.latestPick(ctx, k.ID, k.TitleKey); perr != nil || picked {
			return Job{}, cmp.Or(perr, ErrPicked)
		}
		if better {
			found := ""
			if ask.answer != nil {
				found = WithAnswer("", ask.answer, false)
			}
			replaces := &cur
			if err != nil {
				replaces = nil
			}
			job, made, uerr := st.startUpgrade(ctx, k, k.TitleKey, ask, replaces, Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobUpgrade, Batch: batch, ResumeRelease: found})
			if uerr != nil || made {
				return job, uerr
			}
		}
		if ask.answer != nil {
			return Job{}, ErrChanged // it misses its copy now, and this was for a better one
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
		next := Job{Kind: JobRetry, Batch: batch}
		if ask.list && cur.Outcome == JobNoRelease {
			// What was waited for the episode that was here before counts for nothing.
			_, givenUp, err := st.asks(ctx, k.ID, ask.now)
			if err != nil {
				return Job{}, err
			}
			if !givenUp && cur.ofListSince(ask.since) && cur.untried() && cur.KeepRevision == k.Revision {
				return st.dueAgain(ctx, cur)
			}
			if !givenUp {
				next.Outcome, next.WaitingSince, next.ResumeRelease = cur.Outcome, cur.WaitingSince, OnlyWaits(cur.ResumeRelease)
			}
		}
		return st.supersede(ctx, cur, next)
	case errors.Is(err, ErrNotFound) && a == ActionRetry:
		return Job{}, ErrNotEligible
	case errors.Is(err, ErrNotFound):
		return st.AddJob(ctx, Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobRetry, Batch: batch})
	}
	return Job{}, err
}

// actOnVersions is Act for a title in several versions, by the rows that stand (all), for
// those of them that are pressed (ofVersion). A Search is for all of these, in one batch and
// with one round of questions: for the copy of each that misses one, and for a better copy of
// each other, by its own copy and profile. What one version refuses (refusesOne) is the answer
// only if no other goes on, first that of one that misses its copy. But a title whose key is
// another episode's now is given up in all versions at once, whichever is pressed: that waits
// until none is at work.
func (s Service) actOnVersions(ctx context.Context, tx *sql.Tx, st *Store, all, rows []Keep, a Action, ask searchAsk) (next Job, err error) {
	var held []Keep // those that have their copy
	if a == ActionSearch {
		givenUp, err := st.givenUp(ctx, tx, all, ask.now)
		if err != nil {
			return Job{}, err
		}
		if givenUp {
			rows = all
		}
		var missing, unsure []Keep
		for _, r := range rows {
			if givenUp { // a copy it has is of the episode before
				missing = append(missing, r)
				continue
			}
			switch err := st.replaceable(ctx, r.ID, r.TitleKey); {
			case errors.Is(err, errUnsure):
				unsure = append(unsure, r)
			case errors.Is(err, errNoCopy):
				missing = append(missing, r)
			case err != nil && !errors.Is(err, ErrAccountFrozen):
				return Job{}, err
			case !ask.missing:
				held = append(held, r)
			}
		}
		if len(missing) == 0 && !ask.missing {
			missing = unsure
		}
		if rows = slices.Concat(missing, held); len(rows) == 0 {
			return Job{}, errCopied
		}
	}
	batch, refused := ask.batch(), ErrNotEligible
	for i, r := range rows {
		err := cmp.Or(s.profileGone(r), st.eligible(ctx, r.ID))
		var j Job
		if err == nil {
			j, err = st.act(ctx, tx, r, a, ask, i >= len(rows)-len(held), batch)
		}
		switch {
		case err == nil && next.ID == 0:
			next = j
		case err == nil:
		case refusesOne(err), len(rows) == 1:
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

// refusesOne reports that a Search is refused for a version, which keeps no other from it.
func refusesOne(err error) bool {
	return slices.ContainsFunc([]error{ErrBusy, ErrNotEligible, ErrPicked, ErrProfileGone, // of any
		ErrUpgradesOff, ErrUnknownTarget, ErrUnknownCopy, ErrAccountFrozen, ErrReached, ErrOlderServer, errCopied, // of one that has its copy
	}, func(no error) bool { return errors.Is(err, no) })
}

// givenUp reports whether the title whose versions have these rows is given up to the
// episode that its key is now (asks). That goes for all of them at once: it is ErrBusy
// while one is at work for the one before.
func (s *Store) givenUp(ctx context.Context, tx *sql.Tx, rows []Keep, now Story) (bool, error) {
	_, givenUp, err := s.asks(ctx, rows[0].ID, now)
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

// givesWay reports a job that nobody pressed for: a Search takes its place at any time.
func (j Job) givesWay() bool {
	return j.Kind == JobPutBack || j.Kind == JobSeason || j.Automatic()
}

// busy reports whether something is at work for a row or in line to be, or an add of it is
// open. What gives way to a Search is in nobody's way until it runs.
func (s *Store) busy(ctx context.Context, tx *sql.Tx, k Keep) (bool, error) {
	open, err := s.TitleDispatches(ctx, k.ID, k.TitleKey)
	if err != nil || len(open) > 0 {
		return true, err
	}
	j, err := s.activeJob(ctx, tx, k.ID, k.TitleKey)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && (j.Status == JobRunning || j.Status != JobParked && !j.givesWay()), err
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

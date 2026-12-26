package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// What the feeds brought counts as well for a title that is kept by itself: a film,
// or an episode that a person keeps. Its job waits between two searches. The leader
// looks at the feeds' rows for it, out of its turn after a new one (seasonHints) and
// once a day, and only when there is a release that Keep would take it writes that
// into the job and has it run now (offerFed). The job tries just that, and asks no
// indexer. Without a copy or an add from it the job waits on as if nothing had been
// (Job.WaitOn).
//
// It is offered torrents while an account takes an add, and NZBs while the household has Usenet
// providers, whatever the accounts say.

// titleFedStep changes no table. It is the version by which a server says that it
// knows such an offer: an older one would search when it is meant to try it.
const titleFedStep = 47

// TitleNZBStep is that of an offer with NZBs. It changes no table either. An older server
// has no rules for these.
const TitleNZBStep = feedNZBStep

func init() {
	store.Register("keep", titleFedStep, "")
	store.Register("keep", TitleNZBStep, "")
}

const (
	// sweepFirst is when the titles that wait are looked at in a new term, sweepEvery
	// how often: that finds what no hint did. sweepPart is how many are read at once.
	sweepFirst = time.Hour
	sweepEvery = 24 * time.Hour
	sweepPart  = 50
	// aTitle is the season of a hint for a title that is kept by itself.
	aTitle = -1
)

// fedOffer is the resume record of a job that is to try what the feeds brought:
// the releases, best first, and how the job waited before, its own record (Was)
// among it. It stays as it is for the whole try, which has no record of its own.
type fedOffer struct {
	Picks    []Pick     `json:"picks"`
	Was      string     `json:"was,omitempty"`
	Wait     int64      `json:"wait,omitempty"`
	Retry    int64      `json:"retry,omitempty"`
	Since    int64      `json:"since,omitempty"`
	Outcome  JobOutcome `json:"outcome,omitempty"`
	Coverage string     `json:"coverage,omitempty"`
	Found    bool       `json:"found,omitempty"`
	List     bool       `json:"list,omitempty"` // they were found for a list of titles
}

func (o fedOffer) encode() (string, error) {
	b, err := json.Marshal(map[string]fedOffer{"fed": o})
	return string(b), err
}

func (j Job) fedOffer() *fedOffer {
	var r struct {
		Fed *fedOffer `json:"fed"`
	}
	if !strings.HasPrefix(j.ResumeRelease, `{"fed":`) || json.Unmarshal([]byte(j.ResumeRelease), &r) != nil {
		return nil
	}
	return r.Fed
}

// Fed are the releases of the feeds that the job tries now, without a search; ok
// is false if it does not.
func (j Job) Fed() (picks []Pick, ok bool) {
	if o := j.fedOffer(); o != nil {
		return o.Picks, true
	}
	return nil, false
}

// FedNZBs reports whether there are NZBs among those (Fed).
func (j Job) FedNZBs() bool {
	picks, _ := j.Fed()
	return slices.ContainsFunc(picks, func(p Pick) bool { return p.Protocol == UsenetProtocol })
}

// Tries are the releases that the job tries without a search: those of the feeds (Fed), or
// a season's NZBs. ok is false for a job that searches or has one release.
func (j Job) Tries() (picks []Pick, ok bool) {
	if picks = j.NZBs(); len(picks) > 0 {
		return picks, true
	}
	return j.Fed()
}

// openTo reports whether the job may still be offered p, and from when: nothing was
// said of the release yet, neither by an account it was sent to nor by the job itself
// (RefuseFed).
func (j Job) openTo(p Pick, now time.Time) (from time.Time, ok bool) {
	said := Spent(j.Attempts, p.Release, p.Content) || slices.ContainsFunc(j.Attempts, func(a Attempt) bool {
		return (a.Outcome == AttemptUnfit || a.Outcome == AttemptNoFile) && a.about(p.Release, p.Content)
	})
	return HeldUntil(j.Attempts, p.Release, p.Content, now), !said
}

// RefuseFed notes that the job takes none of what is left of its offer, for whatever
// reason: it is not offered that again.
func (j *Job) RefuseFed(now time.Time) {
	picks, _ := j.Fed()
	for _, p := range picks {
		if from, ok := j.openTo(p, now); ok && from.IsZero() {
			*j = NoteAttempts(*j, []Attempt{{ReleaseID: p.Release, Outcome: AttemptUnfit, Content: p.Content}}, now)
		}
	}
}

// WaitOn ends the try: the job waits as it did before it was offered what the feeds
// brought. What was sent and refused stays in its history.
func (j *Job) WaitOn() {
	o := j.fedOffer()
	if o == nil {
		return
	}
	j.Status, j.Outcome, j.Reason, j.Coverage, j.Found, j.Park = JobParked, o.Outcome, "", o.Coverage, o.Found, ""
	j.WaitUntil, j.RetryAt, j.WaitingSince = fromMS(o.Wait), fromMS(o.Retry), fromMS(o.Since)
	j.WaitProviderID, j.WaitAccountFP, j.FlagAt, j.SelectionStop = "", "", time.Time{}, ""
	j.ResumeRelease = o.Was
}

// waitsSQL is the one rule for the jobs j that are offered what the feeds brought,
// with the time now: a title's own job that waits for its next search or its next
// try, or for its title to be out (Feeds.When says what of that may be offered
// already), not for a person, an account or an add. Its title has no
// copy or has lost it, and is as the job was made for it. One that puts a lost copy
// back (Job.Repairs) is none: its loss does not say another. The three states are
// those of the index keep_jobs_active, by which a part of
// the waiting jobs or those of a title are found; the plus keeps SQLite from walking
// through all deadlines instead (TestWaitingPlans).
var waitsSQL = jobWaitsSQL + ` AND ` + stillMissingSQL

// stillMissingSQL is what the title of the job j says of that, and that no add of it is open.
var stillMissingSQL = lacksCopySQL(`
  AND k.revision=j.keep_revision AND b.revision=j.binding_revision`)

// lacksCopySQL is whether the title of the job j has no copy or has lost it, with what else is asked
// of its row k and its choice b, and that no add of it is open.
func lacksCopySQL(and string) string {
	return `EXISTS(SELECT 1 FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id WHERE b.keep_id=j.keep_id AND b.title_key=j.title_key AND k.scope='title'
  AND (j.kind<>'put-back' AND (b.hold_id IS NULL OR EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.why<>'back')) OR j.kind='put-back' AND ` + anotherSQL + `)` + and + `)
 AND NOT EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.keep_id=j.keep_id)`
}

// jobWaitsSQL is what the job's own row says of that.
var jobWaitsSQL = `j.status='waiting' AND j.status IN ('queued','running','waiting') AND +j.due_at>? AND j.kind IN ('add','retry','put-back') AND j.reason='' AND j.outcome IN ('no-release','exhausted','waiting','unreleased')
 AND j.park='' AND j.selection_stop='' AND j.wait_account_fp=''`

var (
	waitingTitlesSQL = `SELECT j.keep_id,j.title_key FROM keep_jobs j WHERE ` + waitsSQL + ` AND j.keep_id>? ORDER BY j.keep_id,j.title_key`
	// The titles that can wait are read whole for each batch of rows, by their jobs
	// alone; the rule is asked for those that a row can be of.
	mayWaitSQL     = `SELECT j.keep_id,j.title_key FROM keep_jobs j WHERE ` + jobWaitsSQL
	theyWaitSQL    = `SELECT j.title_key FROM keep_jobs j WHERE ` + waitsSQL + ` AND j.keep_id`
	waitingJobsSQL = `SELECT j.id FROM keep_jobs j WHERE ` + waitsSQL + ` AND j.keep_id IN (SELECT keep_id FROM keep_bindings WHERE title_key=?) AND j.title_key=? ORDER BY j.id`
	titleAtWorkSQL = `SELECT EXISTS(SELECT 1 FROM keep_jobs j WHERE j.keep_id IN (SELECT keep_id FROM keep_bindings WHERE title_key=?) AND j.title_key=? AND (j.status IN ('queued','running') OR j.status='waiting' AND j.due_at<=?))`
	offerFedSQL    = `UPDATE keep_jobs AS j SET resume_release=?,wait_until=0,retry_at=0,due_at=0,revision=revision+1,updated_at=? WHERE id=? AND revision=? AND ` + waitsSQL
)

// titleRankSQL is the rank of titles that are kept by themselves (rankSQL).
var titleRankSQL = `SELECT title_key,` + rankSQL("keep_titles.id") + ` FROM keep_titles WHERE scope='title' AND slot='` + AutoSlot + `' AND title_key`

// hintRankSQL is that of the hints at titles: the first rank of the jobs that the title has at work
// (jobRankSQL), and 1 without any, for nobody waits then for what the feeds have.
var hintRankSQL = `SELECT title_key,CASE WHEN EXISTS(SELECT 1 FROM keep_bindings b JOIN keep_jobs ON keep_jobs.keep_id=b.keep_id AND keep_jobs.title_key=b.title_key AND keep_jobs.status IN ('queued','running','waiting')
 WHERE b.title_key=keep_titles.title_key AND ` + jobRankSQL + `=0) THEN 0 ELSE 1 END FROM keep_titles WHERE scope='title' AND slot='` + AutoSlot + `' AND title_key`

// keptShowRankSQL is that of shows.
var keptShowRankSQL = `SELECT title_key,` + rankSQL("keep_titles.id") + ` FROM keep_titles WHERE scope='show' AND slot='` + AutoSlot + `' AND title_key`

// mayWait are the titles by their keeps that such a job may wait for.
func (s *Store) mayWait(ctx context.Context, now time.Time) (map[int64]core.RatingKey, error) {
	out := map[int64]core.RatingKey{}
	return out, s.each(ctx, mayWaitSQL, func(rows *sql.Rows) error {
		var keep int64
		var key core.RatingKey
		err := rows.Scan(&keep, &key)
		out[keep] = key
		return err
	}, ms(now))
}

// theyWait are the titles of keeps that one does wait for.
func (s *Store) theyWait(ctx context.Context, keeps []int64, now time.Time) (keys []core.RatingKey, err error) {
	for part := range slices.Chunk(keeps, 256) {
		if err := s.each(ctx, theyWaitSQL+` IN (`+marks(len(part))+`)`, func(rows *sql.Rows) error {
			var key core.RatingKey
			err := rows.Scan(&key)
			keys = append(keys, key)
			return err
		}, append([]any{ms(now)}, anys(part)...)...); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// waitingTitles are the titles that up to n such jobs wait for, of the keeps after
// one, and the last of those keeps; n is 0 for all.
func (s *Store) waitingTitles(ctx context.Context, after int64, n int, now time.Time) (keys []core.RatingKey, last int64, err error) {
	q := waitingTitlesSQL
	if n > 0 {
		q += limit(n)
	}
	last = after
	err = s.each(ctx, q, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&last, &key)
		keys = append(keys, key)
		return err
	}, ms(now), after)
	return keys, last, err
}

// waitingJob is such a job, and what its title is kept as.
type waitingJob struct {
	Job
	as    core.KeepAsker
	about Story
}

func (s *Store) waitingJobs(ctx context.Context, key core.RatingKey, now time.Time) (out []waitingJob, _ error) {
	var ids []int64
	if err := s.each(ctx, waitingJobsSQL, func(rows *sql.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, ms(now), key, key); err != nil {
		return nil, err
	}
	for _, id := range ids {
		j, err := s.Job(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !j.TriesLeft(0) {
			continue
		}
		k, err := s.Get(ctx, j.KeepID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		about, _, err := s.About(ctx, j.KeepID, j.TitleKey)
		if err != nil {
			return nil, err
		}
		out = append(out, waitingJob{j, k.Asker(), about})
	}
	return out, nil
}

// atWork reports whether a job of the title is at work, or about to be.
func (s *Store) atWork(ctx context.Context, key core.RatingKey, now time.Time) (is bool, err error) {
	return is, s.db.QueryRowContext(ctx, titleAtWorkSQL, key, key, ms(now)).Scan(&is)
}

// offerFed has a job that waits run now, to try these releases (Job.Fed), which were found
// for a list of titles if list is set. false: it is not as it was read any more.
func (s *Store) offerFed(ctx context.Context, j Job, picks []Pick, list bool) (bool, error) {
	record, err := fedOffer{List: list, Picks: picks, Was: j.ResumeRelease, Wait: ms(j.WaitUntil), Retry: ms(j.RetryAt), Since: ms(j.WaitingSince), Outcome: j.Outcome, Coverage: j.Coverage, Found: j.Found}.encode()
	if err != nil {
		return false, err
	}
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		return changedRows(st.db.ExecContext(ctx, offerFedSQL, record, ms(at), j.ID, j.Revision, ms(at)))
	})
	if err == nil && n > 0 {
		s.wake(ctx)
	}
	return n > 0, err
}

// hurryOffers is for those of the jobs that try what the feeds brought or a list of titles
// found, once somebody waits for them. The try goes on, and is that person's from now on. It is
// hurrySQL for them too, and if he joins the title wakeForPeople: the wait which that ends is
// the one that the offer has put aside. where selects among the jobs that are not over.
func (s *Store) hurryOffers(ctx context.Context, joins bool, where string, args ...any) error {
	jobs, err := s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE resume_release LIKE '{"fed":%' AND status IN ('queued','running','waiting') AND `+where+` ORDER BY id`, args...)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		o := j.fedOffer()
		if o == nil || o.Outcome != JobNoRelease && !o.List && !joins {
			continue
		}
		if o.List = false; joins {
			o.Wait, o.Retry = 0, 0
		}
		if o.Outcome == JobNoRelease {
			o.Wait, o.Since = 0, 0
		}
		b, err := json.Marshal(o)
		if err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_jobs SET resume_release=? WHERE id=?`, withField(j.ResumeRelease, "fed", b), j.ID); err != nil {
			return err
		}
	}
	return nil
}

// lookAtTitle looks for a title that waits at what the feeds brought. Without a
// release for it nothing is written. After an error the hint stays (Next).
func (t *Seasons) lookAtTitle(ctx context.Context, key core.RatingKey, now time.Time) error {
	hint, feeds := seasonKey{key, aTitle}, t.feeds()
	if feeds == nil {
		delete(t.hints.due, hint)
		return nil
	}
	jobs, err := t.Store.waitingJobs(ctx, key, now)
	if err != nil {
		return err
	}
	if len(t.importing) > 0 {
		all := len(jobs)
		jobs = slices.DeleteFunc(jobs, func(j waitingJob) bool {
			open, oerr := t.Store.importingKeep(ctx, j.KeepID)
			err = errors.Join(err, oerr)
			return open
		})
		if err != nil {
			return err
		}
		if len(jobs) < all { // what its import has comes first, and the hint is for later
			defer func() { t.hints.hint(hint, now.Add(hintEvery)) }()
		}
	}
	var title *core.Title
	if len(jobs) > 0 {
		if title, err = feeds.Title(ctx, key); err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	jobs = slices.DeleteFunc(jobs, func(j waitingJob) bool { return title == nil || title.Key != key || j.about.Other(StoryOf(title)) })
	round := t.hints.rounds[key]
	jobs = slices.DeleteFunc(jobs, func(j waitingJob) bool { return round != nil && round.had[j.KeepID] })
	if len(jobs) == 0 {
		delete(t.hints.due, hint) // nobody waits, or its key is another's now
		if _, kept := t.hints.kept[key]; kept {
			if kept, err = t.Store.atWork(ctx, key, now); err != nil {
				t.hints.hint(hint, now)
				return err
			}
			if kept {
				t.hints.hint(hint, now.Add(hintEvery)) // or nobody does yet
			} else {
				delete(t.hints.kept, key)
			}
		}
		t.hints.ends(key)
		return nil
	}
	delete(t.hints.kept, key)
	loading, had, again, err := t.offerTitle(ctx, feeds, title, jobs, now)
	if errors.Is(err, core.ErrSourceUnavailable) || errors.Is(err, core.ErrNotFound) {
		err = nil // nobody can tell, and the next look asks again
	}
	if err != nil || ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	if t.hints.looks(hint, now); loading {
		t.hints.loads(hint, now)
	}
	if !again.IsZero() && round == nil {
		t.hints.hint(hint, again)
	} else if !again.IsZero() {
		round.again = earliest(round.again, again)
	}
	if had == 0 || len(jobs) == 1 {
		t.hints.ends(key)
		return nil
	}
	if round == nil {
		round = &fedRound{had: map[int64]bool{}, again: again}
		if t.hints.rounds == nil {
			t.hints.rounds = map[core.RatingKey]*fedRound{}
		}
		t.hints.rounds[key] = round
	}
	round.had[had], t.hints.due[hint] = true, now // the others, once that add is open (tries)
	return nil
}

// keep has the hint at a title stay while its job is at work, for it says of something that the
// title can have only later. forPeople: only of what there is for those that somebody waits for
// it could have it now. That is worth another look once its rank goes from 1 to 0 (joined), so not
// if somebody waits for it already.
func (h *seasonHints) keep(title core.RatingKey, forPeople bool) {
	if h.kept == nil {
		h.kept = map[core.RatingKey]bool{}
	}
	h.kept[title] = h.kept[title] || forPeople && h.ranks[title]
}

// joined has a title looked at now whose hint waits because nobody waited for it, once
// somebody does.
func (h *seasonHints) joined(ofLists map[core.RatingKey]bool, now time.Time) {
	for title, forPeople := range h.kept {
		if hint := (seasonKey{title, aTitle}); forPeople && !ofLists[title] {
			if h.kept[title] = false; h.due[hint].After(now) {
				h.due[hint] = now
			}
		}
	}
}

// ends ends the round of a title, if there is one.
func (h *seasonHints) ends(title core.RatingKey) {
	if r := h.rounds[title]; r != nil {
		if delete(h.rounds, title); !r.again.IsZero() {
			h.hint(seasonKey{title, aTitle}, r.again)
		}
	}
}

// offerTitle offers the first of the jobs for a title that there is something for
// what there is. loading says that something of an anime is not known yet, and had is the
// keep that was offered something, 0 for none. again is when the first can be had of what is
// there and cannot be had now, zero for nothing: every look says so anew, whoever hinted at the
// title meanwhile. What another version has an open add of is offered as any other: the job
// waits for that then (OthersUntil).
func (t *Seasons) offerTitle(ctx context.Context, feeds *Feeds, title *core.Title, jobs []waitingJob, now time.Time) (loading bool, had int64, again time.Time, err error) {
	giveWay := func() bool { return ctx.Err() != nil }
	since, takes := time.Time{}, func(core.Release) bool { return true }
	if feeds.When != nil {
		if since, takes, err = feeds.When(ctx, title); err != nil || takes == nil {
			return false, 0, again, err
		}
	}
	rows, err := feeds.find(ctx, feedRoot(title), now, giveWay)
	if err != nil || rows == nil {
		return errors.Is(err, errLoading), 0, again, err
	}
	if t.titleNZBs {
		rows.offered = append(rows.offered, rows.nzbs...)
	}
	if rows.offered = slices.DeleteFunc(rows.offered, func(r core.Release) bool { return !takes(r) }); len(rows.offered) == 0 {
		return false, 0, again, nil
	}
	var asks []core.KeepSeasonEpisode
	for _, j := range jobs {
		asks = append(asks, core.KeepSeasonEpisode{Title: title, KeepAsker: j.as, HomeSince: since})
	}
	refusals, err := t.Store.Refusals(ctx, title.Key)
	if err != nil {
		return false, 0, again, err
	}
	found := feeds.rank(ctx, asks, rows, giveWay)
	gaps := feeds.gaps(ctx, asks, found)
	can := t.titleMeans(ctx, now)
	if can.stored, err = t.storedOf(ctx, nzbsOf(found)); err != nil {
		return false, 0, again, err
	}
	for i, r := range found {
		loading = loading || errors.Is(r.Err, errLoading)
		if r.Err != nil {
			continue
		}
		nobody, err := t.Store.Unattended(ctx, jobs[i].Job)
		if err != nil {
			return loading, 0, again, err
		}
		j := jobs[i]
		var open []fedOpen
		seen := map[string]bool{}
		for n, rel := range r.Eligible {
			p := fedPick(rel, StoryOf(title))
			p.Private, p.Listed = p.Private || rows.private[p.Content], rows.fedAt[p.offerKey()]
			from, ok := j.openTo(p, now)
			if !ok || seen[p.offerKey()] || !p.usable() || p.Content != "" && slices.Contains(gaps[i], p.Content) || refusals.Covers(j.KeepID, title.Key, rel, time.Time{}) {
				continue
			}
			until, ever := can.has(ctx, p, nobody)
			if !ever {
				continue
			}
			if until = later(until, from); until.After(now) {
				again = earliest(again, until)
				t.hints.keep(title.Key, nobody && p.Protocol == UsenetProtocol)
				continue
			}
			seen[p.offerKey()] = true
			open = append(open, can.open(p, r, n))
		}
		picks := inFedOrder(open)
		if len(picks) == 0 {
			continue
		}
		switch ok, err := t.Store.offerFed(ctx, j.Job, picks, false); {
		case err != nil:
			return loading, 0, again, err
		case ok:
			t.hints.tries = append(slices.DeleteFunc(t.hints.tries, func(o fedTry) bool { return o.job == jobs[i].ID }), fedTry{job: j.ID, picks: picks, since: now, nobody: nobody})
			return loading, j.KeepID, again, nil
		}
	}
	return loading, 0, again, nil
}

// fedOpen is a release that a job can be offered now.
type fedOpen struct {
	pick   Pick
	step   int  // its quality for the profile
	stored bool // it is an NZB that is stored
}

// nzbsOf are the NZBs that the reviews of titles found, by their offerKey.
func nzbsOf(found []core.KeepSeasonReview) map[string]Pick {
	nzbs := map[string]Pick{}
	for _, r := range found {
		for _, rel := range r.Eligible {
			if p := fedPick(rel, Story{}); p.Protocol == UsenetProtocol && p.usable() {
				nzbs[p.offerKey()] = p
			}
		}
	}
	return nzbs
}

// open is the pick p, the one at n of the review r.
func (t titleMeans) open(p Pick, r core.KeepSeasonReview, n int) fedOpen {
	of := fedOpen{pick: p, stored: t.stored[p.offerKey()]}
	if n < len(r.Steps) {
		of.step = r.Steps[n]
	}
	return of
}

// inFedOrder are the releases in the order in which the job tries them. That is the ranking's,
// but of one quality an NZB that is stored comes first, for it costs nothing, and one that is
// not comes last: it costs a download of its indexer's day, and a torrent none. Of torrents, of
// NZBs to download and of those that are stored it is each as many as a search writes down.
func inFedOrder(open []fedOpen) (picks []Pick) {
	cost := func(o fedOpen) int {
		switch {
		case o.stored:
			return 0
		case o.pick.Protocol != UsenetProtocol:
			return 1
		}
		return 2
	}
	for rest := open; len(rest) > 0; {
		n := 1
		for n < len(rest) && rest[n].step == rest[0].step {
			n++
		}
		slices.SortStableFunc(rest[:n], func(a, b fedOpen) int { return cmp.Compare(cost(a), cost(b)) })
		rest = rest[n:]
	}
	most, had := [...]int{AskedNZBs, askedTorrents, AskedNZBs}, [3]int{}
	for _, o := range open {
		if had[cost(o)]++; had[cost(o)] <= most[cost(o)] {
			picks = append(picks, o.pick)
		}
	}
	return picks
}

// titleMeans is what titles that are kept by themselves, and those that have a copy, can get at
// a look.
type titleMeans struct {
	*Seasons
	now      time.Time
	torrents bool      // an account takes adds, as far as the settings go
	room     time.Time // when one has room again, zero for now
	dark     bool      // no account that takes adds can be read, or one that cannot has been waited for
	unread   time.Time // until when an account that cannot be read keeps them from NZBs, zero for now
	indexers map[bool]map[string]core.KeepIndexer
	stored   map[string]bool // the NZBs that are stored (Seasons.storedOf)
}

func (t *Seasons) titleMeans(ctx context.Context, now time.Time) titleMeans {
	can := titleMeans{Seasons: t, now: now, torrents: t.adds, room: t.room, indexers: map[bool]map[string]core.KeepIndexer{}}
	if !t.titleNZBs {
		return can
	}
	if t.Takers != nil && len(t.takers()) == 0 {
		can.dark, can.room = true, later(can.room, now.Add(seasonRetry))
	}
	if !t.unread.IsZero() {
		if can.unread = t.unread.Add(UnreadHolds); !can.unread.After(now) {
			// A torrent would have the job wait for the account, and its NZBs with it.
			can.dark, can.room = true, later(can.room, now.Add(UnreadHolds))
		}
	}
	return can
}

// has is until when a release that the feeds brought cannot be had, zero for now, and whether it
// can ever be had. nobody says that nobody waits for the job
// (Job.Unattended): of an indexer's day that leaves it less than others. Then what seasons' jobs
// were told holds for it too (Seasons.heard), and never for a job that somebody waits for. An
// NZB that is stored needs no indexer to give it out, but its indexer has to be there.
func (t titleMeans) has(ctx context.Context, p Pick, nobody bool) (until time.Time, ever bool) {
	if p.Protocol != UsenetProtocol {
		return t.room, t.torrents
	}
	if !t.titleNZBs {
		return until, false
	}
	of, there := core.KeepIndexer{}, true
	if t.Indexers != nil {
		if t.indexers[nobody] == nil {
			t.indexers[nobody] = t.Indexers(ctx, nobody)
		}
		of, there = t.indexers[nobody][p.Source]
	}
	switch stored := t.stored[p.offerKey()]; {
	case !there, of.Never && !stored:
		return until, false
	case stored:
		return t.unread, true
	case nobody:
		until = t.heard[p.Source]
	}
	return later(until, later(t.unread, of.Until)), true
}

// fedRound is one turn of each of the versions of a title: one that came to nothing has its
// next only once the others have had theirs.
type fedRound struct {
	had   map[int64]bool // the keeps that had it
	again time.Time      // when to look at the title once more after the round, zero for never
}

// fedTry is an offer that a job was made in this term, until its try is over.
type fedTry struct {
	job    int64
	picks  []Pick
	since  time.Time
	next   time.Time // when to look at it again, once the others need not wait for it
	nobody bool      // nobody waits for its title (Store.Unattended): what a person wants does not wait for it
}

// tries follows the tries of the offers. next is when to look at them again. on says that the
// others wait for one, and people that also what they want does. One at a time is, in a leader's
// term: the first add shows whether there is room at all. They wait no longer once it has an add
// open or waits for that of another version (Job.AtWork), and seasonRetry after the offer in any
// case.
//
// This is the rule for how a try ends. What was said of a release, by the job or by an
// account, is in the job's history, and it is not offered that again (Job.openTo). If
// nothing was said of one, because somebody plays, for want of room or time or because
// an account cannot be read, the title is hinted at again: once there is room, or
// seasonRetry later, and for an NZB never sooner, whatever the accounts say. The others have their turn before that, and so have the other versions
// of the title (fedRound). One that has its copy now is hinted at for a better one.
func (t *Seasons) tries(ctx context.Context, room bool, now time.Time) (on, people bool, next time.Time, err error) {
	h := &t.hints
	var left []fedTry
	for _, try := range h.tries {
		if !try.next.After(now) {
			j, err := t.Store.Job(ctx, try.job)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return false, false, next, err
			}
			if _, fed := j.Fed(); !fed || !j.active() {
				switch j.Status {
				case JobParked:
					h.tryAgain(j, try.picks, room, now)
				case JobDone:
					h.hint(seasonKey{rootOf(j.TitleKey), aCopy}, now) // the best may not have been to be had
				}
				continue
			}
			open, err := t.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
			if err != nil {
				return false, false, next, err
			}
			if now.Before(try.since.Add(seasonRetry)) && j.AtWork() && !slices.ContainsFunc(open, func(d Dispatch) bool { return d.JobID == j.ID }) {
				on, people, next = true, people || !try.nobody, earliest(next, now.Add(time.Minute)) // its end wakes sooner
			} else {
				try.next = now.Add(seasonRetry)
			}
		}
		if left = append(left, try); try.next.After(now) {
			next = earliest(next, try.next)
		}
	}
	h.tries = left
	return on, people, next, nil
}

// tryAgain hints at the title of a job whose try is over, for what nothing was said of.
func (h *seasonHints) tryAgain(j Job, picks []Pick, room bool, now time.Time) {
	for _, p := range picks {
		from, ok := j.openTo(p, now)
		if !ok {
			continue
		}
		if at := now.Add(seasonRetry); (room || p.Protocol == UsenetProtocol) && from.Before(at) {
			from = at
		} else if from.IsZero() {
			from = now
		}
		h.hint(seasonKey{j.TitleKey, aTitle}, from)
	}
}

// sweep hints at the titles that wait, a part of them at a time, once a day.
func (t *Seasons) sweep(ctx context.Context, now time.Time) error {
	h := &t.hints
	if t.feeds() == nil || !t.adds && !t.titleNZBs {
		return nil
	}
	if h.sweepAt.IsZero() {
		h.sweepAt = now.Add(sweepFirst)
	}
	if h.sweepAt.After(now) {
		return nil
	}
	for hint, at := range h.due {
		if hint.season == aTitle && !at.After(now) {
			return nil // first those
		}
	}
	keys, last, err := t.Store.waitingTitles(ctx, h.swept, sweepPart, now)
	if err != nil {
		h.sweepAt = now.Add(seasonRetry)
		return err
	}
	for _, key := range keys {
		h.hint(seasonKey{key, aTitle}, now)
	}
	h.swept = last
	if len(keys) < sweepPart {
		h.sweepAt, h.swept = now.Add(sweepEvery), 0
	}
	return nil
}

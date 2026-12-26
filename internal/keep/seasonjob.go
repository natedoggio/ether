package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// A season's job (JobSeason) gets one release for the missing episodes of a
// season that a show keeps. It belongs to one of them, whose file it binds; the
// others are bound to the same torrent afterwards (BindHeld). It carries the
// exact release in its resume_release, as a picked job does (Pick), but has no
// privilege of a pick: the matcher ranks the release by every rule of the show's
// profile and searches for nothing. It sends its release once, and every end of
// that is an end of the job. In place of a torrent it can have NZBs, for its own episode
// alone (Job.NZBs). It tries them one after the other as a film's job does, and is over
// with a copy, with none that is any good for the episode, or once an indexer says when to
// ask again. Without an open add it waits a day at the most
// (SeasonJobWait), with one until that is settled. How it ended says what the season
// may do next (Job.SeasonEnd).
//
// Its kind says so, not its reason: the runner writes the reason anew.

// SeasonJobWait is how long after it was made a season's job may still be waiting
// for something without an add open.
const SeasonJobWait = 24 * time.Hour

// SeasonEnd is what the end of a season's job is about.
type SeasonEnd string

const (
	EndNothing SeasonEnd = ""        // of no release and no account: cancelled, taken over, its title not out or gone
	EndRelease SeasonEnd = "release" // it is refused, dead or did not arrive: not again for the season
	EndAccount SeasonEnd = "account" // no account took it, one did not get it done, or an NZB is to be had later: not again before a time
	// EndNoRoom: a full account was not asked for it, and no other took it, or it was
	// not sent for want of a free place for as long as it may wait. That says nothing
	// of the release before there is room, and is no try of the season's.
	EndNoRoom SeasonEnd = "no-room"
	// EndEpisode: it, or each of its NZBs, is nothing for this episode, whose rules do not take it, or
	// which has no file in it. Another one may have it. If the torrent is on an
	// account by now, a job for that one finds it there and sends nothing.
	EndEpisode SeasonEnd = "episode"
)

// seasonJobStep changes no table. It is the version by which a server says that
// it knows the kind; one that does not closes such a job, which is EndNothing.
const seasonJobStep = 39

// SeasonNZBStep is that of a season's job with NZBs.
const SeasonNZBStep = searchesStep

func init() {
	store.Register("keep", seasonJobStep, "")
}

// SeasonNZBs is how many NZBs a season's job gets at most, as many as are written down of a
// film's search: each one tried can cost a download from the indexer's daily share.
const SeasonNZBs = 10

// NZBs are the NZBs that a season's job tries, best first; none if it has a torrent.
func (j Job) NZBs() []Pick {
	p, ok := ParsePick(j.ResumeRelease)
	if !ok || j.Kind != JobSeason || p.Protocol != UsenetProtocol {
		return nil
	}
	more := p.More
	p.More, p.End, p.EndUntil = nil, "", 0
	return append([]Pick{p}, more...)
}

// carries reports whether the job has what its kind needs.
func (j Job) carries() bool {
	if j.Automatic() {
		found, _ := j.Answer()
		return len(found) > 0 // it never searches
	}
	if j.Kind != JobSeason {
		return true
	}
	p, ok := ParsePick(j.ResumeRelease)
	return ok && len(p.More) < SeasonNZBs && !slices.ContainsFunc(p.More, func(o Pick) bool { return p.Protocol != UsenetProtocol || o.Protocol != UsenetProtocol || !o.usable() })
}

// permitted is wanted for job j. A season's job asks more, for a show gets what
// it misses by itself only while it is set to: the show is a reason of the
// title, is kept, has Auto, and the title has its profile. A person who keeps the
// title too does not stand in for any of that. Of such a title wanted says
// nothing about the show, so while a narrowing of the show is not finished,
// whose pass takes the reason away, there is no permission. A repair asks what
// its turn asked (startable), an upgrade whether the title may have one
// (upgradable), and one that nobody pressed for whether the title takes what the
// feeds bring (takesFed).
func (s *Store) permitted(ctx context.Context, j Job) (bool, error) {
	if j.Kind == JobPutBack {
		not, err := s.startable(ctx, []int64{j.KeepID})
		return err == nil && not[j.KeepID] == "", err
	}
	if ok, err := s.wanted(ctx, j.KeepID); err != nil || !ok || j.Kind != JobSeason && j.Kind != JobUpgrade {
		return ok, err
	}
	if j.Kind == JobUpgrade {
		if ok, err := allowed(s.upgradable(ctx, j)); err != nil || !ok || !j.Automatic() {
			return ok, err
		}
		return s.takesFed(ctx, j.KeepID)
	}
	if ok, err := s.applied(ctx, "keep", showPassStep); err != nil || !ok {
		return false, err
	}
	reasons, err := s.Reasons(ctx, j.KeepID)
	if err != nil {
		return false, err
	}
	return s.filledByShow(ctx, j.KeepID, reasons, func(ShowPolicy) bool { return true })
}

// filledByShow reports whether one of the shows among the reasons of a keep, with a
// policy that is as asked, does something for it by itself.
func (s *Store) filledByShow(ctx context.Context, keep int64, reasons []Reason, as func(ShowPolicy) bool) (bool, error) {
	for _, r := range reasons {
		show := ShowOf([]Reason{r})
		if show == 0 {
			continue
		}
		sh, err := s.readShow(ctx, show)
		if err != nil {
			return false, err
		}
		if !as(sh.policy) {
			continue
		}
		if fills, err := s.filledBy(ctx, sh, []int64{keep}); err != nil || len(fills) > 0 {
			return err == nil, err
		}
	}
	return false, nil
}

// takesFed reports whether the title of a keep takes what the feeds bring: a person or
// a list keeps it by itself, or a show does that gets its episodes by itself and from
// the feeds.
func (s *Store) takesFed(ctx context.Context, keep int64) (bool, error) {
	reasons, err := s.Reasons(ctx, keep)
	if err != nil || slices.ContainsFunc(reasons, func(r Reason) bool { return r.Reason != ReasonMonitor && r.Reason != ReasonLeft }) {
		return err == nil, err
	}
	return s.filledByShow(ctx, keep, reasons, func(p ShowPolicy) bool { return p.Feeds })
}

// filledBy are those of keeps for which the show does something by itself, as
// far as the show and its reason say (permitted); none if it does nothing by
// itself at all, as long as an import is not over that binds what it has (importing).
func (s *Store) filledBy(ctx context.Context, sh showRow, keeps []int64) ([]int64, error) {
	return s.showFills(ctx, sh, keeps, true)
}

// showFills is filledBy, and without waits also while an import is not over: for its own binding.
func (s *Store) showFills(ctx context.Context, sh showRow, keeps []int64, waits bool) ([]int64, error) {
	if !sh.kept || sh.anew || !sh.policy.Auto {
		return nil, nil
	}
	// Each version has the profile of the show's.
	q := `SELECT k.id FROM keep_titles k JOIN keep_reasons r ON r.keep_id=COALESCE(k.version_of,k.id) AND r.reason=? AND r.source=?
 WHERE k.profile=CASE WHEN k.version_of IS NULL THEN ? ELSE (SELECT v.profile FROM keep_titles v WHERE v.version_of=? AND v.slot=k.slot) END AND k.id IN (` + marks(len(keeps)) + `)`
	if sh.narrowed != nil {
		q += ` AND NOT ` + listedSQL("k.id")
	}
	by := showReason(sh.id)
	args := append([]any{by.Reason, by.Source, sh.profile, sh.id}, anys(keeps)...)
	if waits {
		if ok, err := s.applied(ctx, "keep", importStep); err != nil {
			return nil, err
		} else if ok {
			q, args = q+` AND NOT EXISTS(SELECT 1 FROM keep_imports WHERE title_key=? AND step=?)`, append(args, sh.key, ImportKept)
		}
	}
	return s.readIDs(ctx, q, args...)
}

// permittedAdd is permitted for the open add d, whose job is of the kind given,
// "" if the caller does not know. A season's job has to be at work. Of any other
// an add gets its files selected also when its keep has ended, or its item would
// stay half done on the account.
func (s *Store) permittedAdd(ctx context.Context, d Dispatch, kind JobKind) (bool, error) {
	j := Job{ID: d.JobID, KeepID: d.KeepID, TitleKey: d.TitleKey, Kind: kind}
	if err := s.each(ctx, `SELECT kind,status,batch FROM keep_jobs WHERE id=?`, func(rows *sql.Rows) error { return rows.Scan(&j.Kind, &j.Status, &j.Batch) }, d.JobID); err != nil {
		return false, err
	}
	if j.Kind == JobSeason && !j.active() {
		return false, nil
	}
	return s.permitted(ctx, j)
}

// goesWithLists reports whether lists keep the title of keep id and no person does, whoever waits
// for it (ListOnly): once it has left them it can go.
func (s *Store) goesWithLists(ctx context.Context, id int64) (yes bool, err error) {
	title := titleSQL("CAST(? AS BIGINT)")
	return yes, s.db.QueryRowContext(ctx, `SELECT CASE WHEN `+reasonSQL(title, listReasons)+` AND NOT `+reasonSQL(title, peopleReasons)+` THEN 1 ELSE 0 END`, id, id).Scan(&yes)
}

// startSeasonJob makes the season's job that gets p for the vacancy v of show, in
// the transaction of a leader who writes it down with the season. ErrStale: v is
// not as it was read any more, or the show does nothing for it by itself. The
// show is locked first, as for a page (bindPage), so no edit and no stop of it
// comes in between. A show that only lists want gets none while titles are to be let
// go that have left their lists: it can be one of them. The job is due now, and so
// comes after those that people started.
func (s *Store) startSeasonJob(ctx context.Context, tx *sql.Tx, show int64, v Vacancy, p Pick) (Job, error) {
	p.Sent, p.End, p.EndUntil = false, "", 0
	sh, err := s.lockShow(ctx, `id=?`, show)
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	} else if err != nil {
		return Job{}, err
	}
	if lists, err := s.goesWithLists(ctx, show); err != nil {
		return Job{}, err
	} else if lists {
		if leaving, err := s.Departures(ctx); err != nil || leaving {
			return Job{}, cmp.Or(err, ErrStale)
		}
	}
	if _, err := lockKeep(ctx, tx, v.KeepID); errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	} else if err != nil {
		return Job{}, err
	}
	vacant, err := s.Vacancies(ctx, []int64{v.KeepID})
	if err != nil {
		return Job{}, err
	}
	if now, ok := vacant[v.KeepID]; !ok || now != v {
		return Job{}, ErrStale
	}
	if its, err := s.filledBy(ctx, sh, []int64{v.KeepID}); err != nil || len(its) == 0 {
		return Job{}, cmp.Or(err, ErrStale)
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return Job{}, err
	}
	j := Job{KeepID: v.KeepID, Kind: JobSeason, ResumeRelease: p.Encode(), RetryAt: at}
	if ok, err := s.permitted(ctx, j); err != nil || !ok {
		return Job{}, cmp.Or(err, ErrStale)
	}
	return s.addJob(ctx, j)
}

// takeOver makes the active season's job j an ordinary one of a person's batch,
// in the transaction of the press. It stays the same job, so that an open add of
// it is followed and bound as before, and its history still says what became of
// the release. Without an open add it starts now. With one it waits for the
// reading of that, also when a step of it is just sending: the step loses the
// job, as after a restart, and what it sent is found again by its add.
func (s *Store) takeOver(ctx context.Context, tx *sql.Tx, j Job, batch string) error {
	open, err := s.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	set := `kind=?,batch=?,resume_release='',keep_revision=(SELECT revision FROM keep_titles WHERE id=keep_jobs.keep_id),` + releaseBinding
	args := []any{JobAdd, batch}
	i := slices.IndexFunc(open, func(d Dispatch) bool { return d.JobID == j.ID })
	const anew = `reason='',park='',selection_stop='',wait_provider_id='',wait_account_fp='',flag_at=NULL,retry_at=0,adopting_hash='',owner_node='',lease_until=0,`
	switch {
	case i < 0:
		set += anew + `status='queued',outcome='',due_at=0,wait_until=0,waiting_since=0,`
	case j.Status != JobParked:
		read := max(ms(open[i].ReadAt), ms(at))
		set += anew + `status='waiting',outcome='downloading',due_at=?,wait_until=?,waiting_since=?,`
		args = append(args, read, read, ms(at))
	}
	if err := changed(tx.ExecContext(ctx, `UPDATE keep_jobs SET `+set+`revision=revision+1,updated_at=? WHERE id=? AND revision=?`, append(args, ms(at), j.ID, j.Revision)...)); err != nil {
		return err
	}
	if err := s.pressed(ctx, tx, j.KeepID, j.TitleKey, at); err != nil {
		return err
	}
	return s.refreshNeeds(ctx, oneBinding, j.KeepID, j.TitleKey)
}

// LastAttempt is what the job's history says last of the release it carries.
func (j Job) LastAttempt() (Attempt, bool) {
	p, _ := ParsePick(j.ResumeRelease)
	return j.LastOf(p)
}

// LastOf is what the job's history says last of the release p.
func (j Job) LastOf(p Pick) (Attempt, bool) { return lastAttempt(j.Attempts, p.Release, p.Content) }

// Sent reports whether an add of the season's job j was ever begun, whatever
// became of it: also one of which nothing was charged.
func (j Job) Sent() bool {
	p, _ := ParsePick(j.ResumeRelease)
	return j.Adds > 0 || p.Sent
}

// waitedOut reports whether the season's job j is over because no account took its
// release for as long as it may wait, and it was never sent. That says nothing of the
// release, and is no try of the season's. An end by an answer is one, also without a
// send: a season that an account refuses release after release would else go on through
// all there are.
func (j Job) waitedOut() bool {
	what, _ := j.SeasonEnd()
	return what == EndAccount && !j.Sent() && j.UpdatedAt.Sub(j.CreatedAt) >= SeasonJobWait
}

// takeBack undoes noteSent, in the transaction that settles an add that an
// account had no room for: that is none.
func (j *Job) takeBack() {
	if p, ok := ParsePick(j.ResumeRelease); ok && j.Kind == JobSeason {
		p.Sent = false
		j.ResumeRelease = p.Encode()
	}
}

// noteSent writes into the record of the season's job j that its add is begun,
// in the transaction that begins it.
func (s *Store) noteSent(ctx context.Context, j Job) error {
	p, _ := ParsePick(j.ResumeRelease)
	p.Sent = true
	// The job's worker goes on with its revision: it changes no identity.
	return changed(s.db.ExecContext(ctx, `UPDATE keep_jobs SET resume_release=? WHERE id=?`, p.Encode(), j.ID))
}

// endUnproven says of an add that did not arrive that the account's answer is no
// proof of that (Reading.Proven).
const endUnproven = "unproven"

// EndOf is what an end with a as its last word is about, and until when that
// counts (EndAccount). by is what ended its add, where a does not say it
// (Settled.EndedBy).
func EndOf(a Attempt, by string, now time.Time) (SeasonEnd, time.Time) {
	switch a.Outcome {
	case "refused":
		return EndRelease, time.Time{}
	case "not-arrived":
		if by != endUnproven {
			return EndRelease, time.Time{}
		}
	case attemptFailed:
		switch rule, known := stopRules[by]; {
		case a.No != "":
			return EndAccount, now // the next account may take it: the exclusion keeps it off this one
		case a.Account != "":
			return EndAccount, now.Add(ExcludedFor)
		case known && rule != StopRepeats && rule != StopEnds:
			return EndAccount, now.Add(HeldFor) // this server or its login, not the release
		}
		return EndRelease, time.Time{}
	case attemptStalled:
		return EndAccount, now.Add(ExcludedFor)
	case attemptHeld:
		return EndAccount, fromMS(max(a.Until, ms(now)))
	case AttemptUnfit, AttemptNoFile, WrongFile:
		return EndEpisode, time.Time{}
	}
	// A full account on a server without keep/46, none at all, a login that was
	// refused, a request that perhaps never left, or nothing that says more.
	return EndAccount, now.Add(HeldFor)
}

// needless reports that the season's job j was ended because its episode has its copy
// again, whose block was lifted (judge). That says nothing of the release, nor of the season.
func (j Job) needless() bool {
	return j.Kind == JobSeason && j.Status == JobCancelled && j.Reason == lossAllowed
}

// EndSeason ends the season's job j with an outcome that warns nobody, on an
// older server neither.
func (j *Job) EndSeason(what SeasonEnd, until time.Time) {
	p, _ := ParsePick(j.ResumeRelease)
	p.End, p.EndUntil = what, ms(until)
	j.ResumeRelease = p.Encode()
	j.Status, j.Outcome, j.Reason, j.Park, j.SelectionStop = JobFailed, JobNoRelease, "", "", ""
	j.RetryAt, j.WaitUntil, j.WaitingSince = time.Time{}, time.Time{}, time.Time{}
	j.WaitProviderID, j.WaitAccountFP, j.FlagAt = "", "", time.Time{}
}

// RepairWithoutRoom ends the repair j whose account is full until then. That was
// none: its torrent rests until there is room (notBegun).
func (j *Job) RepairWithoutRoom(until time.Time) {
	p, _ := ParsePick(j.ResumeRelease)
	p.End, p.EndUntil = EndNoRoom, ms(until)
	j.ResumeRelease = p.Encode()
	j.Status, j.Outcome, j.Reason, j.Park = JobFailed, JobExhausted, "", ""
	j.RetryAt, j.WaitUntil, j.WaitingSince = time.Time{}, time.Time{}, time.Time{}
}

// SeasonEnd is what the end of a season's job is about, and with EndAccount and
// EndNoRoom until when. A job that is at work, is bound, was cancelled or was closed by a server
// that does not know the kind has none, and neither has one a person took over.
func (j Job) SeasonEnd() (SeasonEnd, time.Time) {
	p, ok := ParsePick(j.ResumeRelease)
	if !ok || j.Kind != JobSeason || j.Status != JobFailed || j.Reason == ReasonInvalidJob {
		return EndNothing, time.Time{}
	}
	return p.End, fromMS(p.EndUntil)
}

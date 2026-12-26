package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Attempt records a candidate verdict in encounter order. A resumed
// release may have more than one entry, for example waiting then added.
type Attempt struct {
	ReleaseID string `json:"release_id"`
	Outcome   string `json:"outcome"`
	// Content is the release's info hash (core.Release.TorrentInfoHash), ""
	// for Usenet and for attempts recorded before it was stored. What was
	// sent, refused or missed is the content: it identifies the attempt
	// (about), because an indexer can give the same content a new id each
	// search and two indexers can list it under different ids.
	Content string `json:"content,omitempty"`
	// Until, on a "held" note, is when the release may be tried again (Unix
	// milliseconds). After an account's no it is how long the job waits for accounts that
	// cannot be asked (Job.WaitsForOthers), and with NoThere it is both.
	Until int64 `json:"until,omitempty"`
	// Account, on a "failed" or "stalled" attempt, is the account that did not
	// get the torrent done (there): the release stays open on every other one. A
	// "failed" attempt without it says that the release is of no use anywhere.
	// The word is the same because an older server knows it. On any other end after
	// which the release may be sent again it is the account that had the add.
	Account string `json:"account,omitempty"`
	// Counted says that the add took one of the job's tries (Job.TriesUsed).
	Counted bool `json:"counted,omitempty"`
	// No, with an Account, is that account's no to the add (Settlement.No), and Size
	// what was too large for it.
	No   string `json:"no,omitempty"`
	Size int64  `json:"size,omitempty"`
	// Indexer, on a "held" note of an NZB, is the one that gives out nothing to Keep before
	// Until, whatever the release.
	Indexer string `json:"indexer,omitempty"`
	// Saved, on one, says that the NZB is stored: it waits for no indexer then.
	Saved bool `json:"saved,omitempty"`
}

// about reports whether a is an attempt on the release id of content hash:
// by content when both are known, by id otherwise.
func (a Attempt) about(id, hash string) bool {
	if a.Content != "" && hash != "" {
		return a.Content == hash
	}
	return a.ReleaseID == id
}

// Same reports whether two attempts are on the same release (about) and say it
// of the same account.
func (a Attempt) Same(b Attempt) bool {
	return a.about(b.ReleaseID, b.Content) && a.Account == b.Account
}

// there reports an attempt on which its account did not get the torrent done.
func (a Attempt) there() bool {
	return a.Account != "" && (a.Outcome == attemptFailed || a.Outcome == attemptStalled)
}

// attemptGone is the note of a pick that a complete search no longer lists.
const attemptGone = "gone"

// seen reports a note of what a search saw of a release. It says nothing of a
// send or of when the release may be tried again.
func (a Attempt) seen() bool {
	switch a.Outcome {
	case "not-held", "no-hash", "missing", "unreadable", "pending", WrongFile, "health-unverified":
		return a.Account == "" && !a.nzb()
	}
	return false
}

// HadToDoWith are the torrents that j sent, was refused, passed over or saw on their way to
// an account: not those that a search only looked for, nor any that has nothing for the title.
func (j Job) HadToDoWith() (out []string) {
	for _, a := range j.Attempts {
		switch {
		case a.Content == "":
		case a.Outcome == AttemptUnfit || a.Outcome == WrongFile || a.Outcome == AttemptNoFile:
			out = slices.DeleteFunc(out, func(hash string) bool { return hash == a.Content })
		case (!a.seen() || a.Outcome == "pending") && !slices.Contains(out, a.Content):
			out = append(out, a.Content)
		}
	}
	return out
}

// Holds reports a hold (HeldNote) that has not ended at now.
func (a Attempt) Holds(now time.Time) bool { return a.Outcome == attemptHeld && a.Until > ms(now) }

// holds are the attempts of j that say when their release may be tried again.
func (j Job) holds(now time.Time) (out []Attempt) {
	for _, a := range j.Attempts {
		if a.Holds(now) {
			out = append(out, a)
		}
	}
	return out
}

// attemptNotes bounds a job's search notes, and by itself its refusals and
// the NZBs it tried.
// Sends are bounded by the job's tries.
const attemptNotes = 256

// NoteAttempts is how a step's notes get into j's history. A note equal to the
// release's last one adds nothing, and neither does one on a release already
// spent (Spent): a later search never overwrites what became of a send. What a
// search saw is not noted while the release is passed over (HeldUntil), nor
// after a note with an account, and not once the history is full. A hold or a
// note with an account takes the place of the oldest thing a search saw, or
// else of the oldest hold that is over (attemptsAfter). That a pick is gone is
// always noted. An NZB that was downloaded and gave no copy takes a try (countsNZB).
func NoteAttempts(j Job, notes []Attempt, now time.Time) Job {
	refusals := 0
	for _, a := range j.Attempts {
		if a.Outcome == "refused" || a.Outcome == AttemptUnfit || a.nzb() || a.Outcome == NZBUnproven {
			refusals++
		}
	}
	for _, a := range notes {
		last, _ := lastAttempt(j.Attempts, a.ReleaseID, a.Content)
		if last.Outcome == a.Outcome && last.Until == a.Until && last.Account == a.Account {
			continue
		}
		full := len(j.Attempts) >= attemptNotes
		switch {
		case a.Outcome == attemptGone:
		case Spent(j.Attempts, a.ReleaseID, a.Content):
			continue
		case a.Outcome == "refused", a.Outcome == AttemptUnfit, a.nzb(), a.Outcome == NZBUnproven:
			if refusals >= attemptNotes {
				continue
			}
			refusals++
		case a.seen():
			if full || last.Holds(now) || slices.ContainsFunc(j.Attempts, func(o Attempt) bool { return o.there() && o.about(a.ReleaseID, a.Content) }) {
				continue
			}
		case a.Outcome == attemptHeld || a.Account != "":
			if !full {
				break
			}
			i := slices.IndexFunc(j.Attempts, Attempt.seen)
			if i < 0 {
				i = slices.IndexFunc(j.Attempts, func(o Attempt) bool { return o.droppable(now) })
			}
			if i >= 0 {
				j.Attempts = slices.Delete(slices.Clone(j.Attempts), i, i+1)
			} else if a.Outcome == attemptHeld {
				continue
			}
		case full:
			continue
		}
		if j.countsNZB(a) {
			j.Adds++
		}
		j = addAttempt(j, a)
	}
	return j
}

// droppable reports a note that a full history may lose. An add that counts is none.
func (a Attempt) droppable(now time.Time) bool {
	return a.seen() || a.Outcome == attemptHeld && !a.Counted && !a.Holds(now)
}

// attemptsAfter is what next has beyond the history old. ok is false when old
// is not in next, in order: a history only grows, but for what a full one may
// lose (droppable).
func attemptsAfter(old, next []Attempt, now time.Time) (added []Attempt, ok bool) {
	for _, a := range old {
		if len(next) > 0 && next[0] == a {
			next = next[1:]
		} else if !a.droppable(now) {
			return nil, false
		}
	}
	return next, true
}

const (
	ReasonAwaitingAdd       = "awaiting-add"
	ReasonAccountUnreadable = "account-unreadable"
	ReasonPicked            = "picked"
	ReasonUnverified        = "health-unverified"
	ReasonFull              = "history-full" // of a job that ended as there is no room for what became of its release
	// ReasonInvalidJob marks a job closed because no claim could accept
	// its stored record.
	ReasonInvalidJob = "invalid-job"
)

// ReasonWaitingForSlot accompanies JobWaiting on a local capacity refusal, and of an upgrade
// that waits for an account. Nothing here goes by it (Job.WaitsForAccount): it is for a server
// from before wait_need.
const ReasonWaitingForSlot = "waiting for a free slot"

// Passive is the wait of a job that only a change or an owner action ends.
// A passive job has no deadline; its Park says what ends the wait.
var Passive = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// Why a passive wait waits. The column is separate from Reason, which
// carries the pick identity and what the owner sees.
const (
	// ParkEvidence waits for new health or selection evidence:
	// fresh evidence or a successor job ends it, never a release.
	ParkEvidence = "evidence"
	// ParkPermanent follows an error no timer can fix. A settings change
	// on its keep, a rekey of its hold or the runner's next start releases
	// it with the current revisions; a bind or unbind of its title cancels
	// it, and the caller starts any successor.
	ParkPermanent = "permanent"
)

// WaitsForAccount reports whether the job waits for an account to take its add. That is said by
// the account that its row names, from the first minute on.
func (j Job) WaitsForAccount() bool {
	return j.WaitAccountFP != "" && j.Park == "" && j.SelectionStop == "" && (j.Outcome == JobWaiting || j.Outcome == JobWaitedTooLong)
}

// Needs is what the account that the job waits for has to take, "" if it does not wait for
// that alone: then something else may be had for its title, and it searches.
func (j Job) Needs() string {
	if !j.WaitsForAccount() {
		return "" // an older server leaves the need as it was
	}
	return j.WaitNeed
}

// SetAccountWait has a job that waits say for which account, and what that has to take. Once
// the wait is no matter of a few minutes (AccountWaited) it gets its one time for a warning,
// counted from the start of the wait: no retry and no other account moves it. A season and an
// upgrade warn nobody.
func (j *Job) SetAccountWait(provider, fp, need string, now, released time.Time) {
	if fp == "" || j.Status != JobParked || j.Outcome != JobWaiting {
		j.WaitProviderID, j.WaitAccountFP, j.WaitNeed, j.FlagAt = "", "", "", time.Time{}
		return
	}
	j.WaitProviderID, j.WaitAccountFP, j.WaitNeed = provider, fp, need
	if j.WaitingSince.IsZero() {
		j.WaitingSince = now
	}
	last := j.WaitingSince.Add(AccountWaited)
	switch {
	case j.Kind == JobSeason || j.Kind == JobUpgrade:
		j.FlagAt = time.Time{}
	case j.FlagAt.IsZero() && (now.After(last) || j.WaitUntil.After(last) || j.InLine()): // a row in line is not written again for that
		delay := 24 * time.Hour
		if age := now.Sub(released); !released.IsZero() && age >= 0 && age <= 14*24*time.Hour {
			delay = 6 * time.Hour
		}
		j.FlagAt = j.WaitingSince.Add(delay)
	}
	if !j.FlagAt.IsZero() && !now.Before(j.FlagAt) {
		j.Outcome = JobWaitedTooLong
	}
}

// SaidNo reports that account said no to an add of the release id of content hash and
// size in this job, or to one that was too large for it and no larger. It is not asked
// again (excluded).
func (j Job) SaidNo(id, hash string, size int64, account string) bool {
	return slices.ContainsFunc(j.Attempts, func(a Attempt) bool {
		return a.saidNo() && a.Account == account && (a.about(id, hash) || a.Size > 0 && size >= a.Size)
	})
}

// saidNo reports an account's no to an add of the job itself.
func (a Attempt) saidNo() bool {
	return a.Counted && a.Outcome == attemptFailed && a.there() && a.No != NoThere
}

// Refused reports that any account said no in this job to an add of the release id of
// content hash.
func (j Job) Refused(id, hash string) bool {
	return slices.ContainsFunc(j.Attempts, func(a Attempt) bool { return a.saidNo() && a.about(id, hash) })
}

// There is until when account is not asked for the release id of content hash, for it
// said in this job that it has the torrent under an item that is not Keep's.
func (j Job) There(id, hash, account string) time.Time {
	var until int64
	for _, a := range j.Attempts {
		if a.No == NoThere && a.Account == account && a.about(id, hash) {
			until = max(until, a.Until)
		}
	}
	return fromMS(until)
}

// WaitsForOthers is until when the job waits for accounts that cannot be asked for what
// others answered an add of: HeldFor from the first no, whatever comes after it. While
// none said no and one has the torrent already, it is HeldFor from that. An upgrade waits as
// long as it holds out (UpgradeHolds). Zero: no account answered so.
func (j Job) WaitsForOthers() time.Time {
	var no, has int64
	for _, a := range j.Attempts {
		switch {
		case a.Until <= 0:
		case a.saidNo() && (no == 0 || a.Until < no):
			no = a.Until
		case a.No == NoThere && (has == 0 || a.Until < has):
			has = a.Until
		}
	}
	until := fromMS(cmp.Or(no, has))
	if j.Kind == JobUpgrade && !until.IsZero() && j.HoldsUntil().After(until) {
		return j.HoldsUntil()
	}
	return until
}

// SetSelectionStop records a safe selection verdict from the original
// job or reconciliation, without displacing an exact pick's reason.
func (j *Job) SetSelectionStop(reason string) {
	j.SelectionStop = reason
	if reason != "" {
		j.Status, j.Outcome = JobParked, JobSelectionStopped
		if j.Park == "" {
			j.Park = ParkEvidence
		}
		j.RetryAt, j.WaitingSince, j.WaitUntil = time.Time{}, time.Time{}, Passive
	} else if j.Outcome == JobSelectionStopped {
		j.Outcome = JobWaiting
	}
}

// StopSelection is SetSelectionStop with the time the title tries again
// (Dispatch.Stopped); zero waits for evidence only.
func (j *Job) StopSelection(reason string, until time.Time) {
	j.SetSelectionStop(reason)
	if reason != "" && !until.IsZero() {
		j.Park, j.WaitUntil = "", until
	}
}

// Due reports whether the runner may claim j at that time.
func (j Job) Due(now time.Time) bool {
	at, ok := dueAt(j).(int64)
	return ok && at <= ms(now)
}

// dueAt is when the runner may next claim j, in database milliseconds, or
// nil when only a change can make it runnable. It is the column due_at and
// matches the claim rule: both the retry and the wait deadline must pass.
// Bulk statements that change a status keep the same rule.
func dueAt(j Job) any {
	switch {
	case j.Status == JobQueued:
		return ms(j.RetryAt)
	case j.Status == JobParked && j.Park == "":
		return max(ms(j.RetryAt), ms(j.WaitUntil))
	}
	return nil
}

func encodeAttempts(attempts []Attempt) ([]byte, error) {
	if attempts == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(attempts)
}

func (j Job) active() bool {
	return j.Status == JobQueued || j.Status == JobRunning || j.Status == JobParked
}

// jobColumnsStep is the newest keep version jobColumns reads a column of; a
// read that can run before it waits for it.
const jobColumnsStep = othersUntilStep

const jobColumns = `id,keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,reason,adds,tried,attempts,retry_at,owner_node,lease_until,resume_release,wait_until,waiting_since,park,coverage,revision,created_at,updated_at,wait_provider_id,wait_account_fp,COALESCE(flag_at,0),selection_stop,found,wait_need,wait_skip,others_until`

func (s *Store) scanJob(row interface{ Scan(...any) error }) (Job, error) {
	j := Job{tries: s.tries()}
	var until, since, created, updated, retry, lease, flag, others int64
	var attempts string
	err := row.Scan(&j.ID, &j.KeepID, &j.TitleKey, &j.KeepRevision, &j.BindingRevision, &j.Batch, &j.Kind, &j.Status, &j.Outcome, &j.Reason, &j.Adds, &j.Tried, &attempts, &retry, &j.OwnerNode, &lease, &j.ResumeRelease, &until, &since, &j.Park, &j.Coverage, &j.Revision, &created, &updated, &j.WaitProviderID, &j.WaitAccountFP, &flag, &j.SelectionStop, &j.Found, &j.WaitNeed, &j.WaitSkip, &others)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	j.FlagAt, j.OthersUntil = fromMS(flag), fromMS(others)
	j.RetryAt, j.LeaseUntil = fromMS(retry), fromMS(lease)
	j.WaitUntil, j.WaitingSince, j.CreatedAt, j.UpdatedAt = fromMS(until), fromMS(since), fromMS(created), fromMS(updated)
	if err = json.Unmarshal([]byte(attempts), &j.Attempts); err != nil {
		// The rest of the row is returned: a list can still show it.
		j.Attempts = nil
		return j, fmt.Errorf("%w: job %d attempts: %v", ErrInvalidJob, j.ID, err)
	}
	return j, nil
}

// AddJob returns the active job for this title, creating one if necessary.
// SupersedeJob is the explicit way to replace active work, StartSeasonJob the
// one to a season's job and startUpgrade the one to an upgrade.
func (s *Store) AddJob(ctx context.Context, j Job) (Job, error) {
	if j.Kind == JobSeason || j.Kind == JobUpgrade {
		return Job{}, fmt.Errorf("%w kind", ErrInvalidJob)
	}
	return s.addJob(ctx, j)
}

func (s *Store) addJob(ctx context.Context, j Job) (Job, error) {
	if j.Status == "" {
		j.Status = JobQueued
	}
	var out Job
	var created bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		k, err := lockKeep(ctx, tx, j.KeepID)
		if err != nil {
			return err
		}
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := validateJob(j, at, 0); err != nil {
			return err
		}
		now := ms(at)
		if j.TitleKey == 0 && k.Scope == ScopeTitle {
			j.TitleKey = k.TitleKey
		}
		if !k.covers(j.TitleKey) {
			return fmt.Errorf("keep: invalid job title")
		}
		out, err = s.activeJob(ctx, tx, k.ID, j.TitleKey)
		if err == nil && out.Kind == JobUpgrade && j.Kind != JobUpgrade {
			err = s.WithTx(tx).giveWay(ctx, out)
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		var revision int64
		err = tx.QueryRowContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(?,?) ON CONFLICT(keep_id,title_key) DO UPDATE SET title_key=excluded.title_key RETURNING revision`, j.KeepID, j.TitleKey).Scan(&revision)
		if err != nil {
			return err
		}
		data, err := encodeAttempts(j.Attempts)
		if err != nil {
			return err
		}
		lists, err := s.WithTx(tx).onlyLists(ctx, j)
		if err != nil {
			return err
		}
		since := now // unless it goes on for another one (beginAnew)
		if !j.CreatedAt.IsZero() {
			since = ms(j.CreatedAt)
		}
		rank, value := ``, ``
		behind := j.behind(lists) // else it has the column's default, if that is there yet
		if j.Kind == JobPutBack {
			if behind, err = s.WithTx(tx).applied(ctx, "keep", listStep); err != nil {
				return err
			}
		}
		if behind {
			rank, value = `,rank`, `,1`
		}
		out, err = s.scanJob(tx.QueryRowContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,batch,kind,status,outcome,reason,adds,tried,attempts,retry_at,owner_node,lease_until,resume_release,wait_until,waiting_since,park,coverage,due_at,revision,created_at,updated_at,wait_provider_id,wait_account_fp,flag_at,selection_stop`+rank+`)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?,?,?,NULLIF(CAST(? AS BIGINT),0),?`+value+`) RETURNING `+jobColumns,
			j.KeepID, j.TitleKey, k.Revision, revision, j.Batch, j.Kind, j.Status, j.Outcome, j.Reason, j.Adds, j.Tried, string(data), ms(j.RetryAt), j.OwnerNode, ms(j.LeaseUntil), j.ResumeRelease, ms(j.WaitUntil), ms(j.WaitingSince), j.Park, j.Coverage, dueAt(j), since, now, j.WaitProviderID, j.WaitAccountFP, ms(j.FlagAt), j.SelectionStop))
		if err != nil {
			return err
		}
		created = true
		switch {
		case j.Kind == JobSeason || j.Kind == JobPutBack || j.Automatic() || since != now: // nobody pressed
		case j.Kind == JobUpgrade: // the season misses nothing here
			s.measure(tx, func(m *measures) { m.presses++ })
		case lists: // nor here, but the episode has a job of its own
			err = s.WithTx(tx).seasonTaken(ctx, k.ID, j.TitleKey, at)
		default:
			err = s.pressed(ctx, tx, k.ID, j.TitleKey, at)
		}
		if err != nil {
			return err
		}
		if err := s.WithTx(tx).refreshNeeds(ctx, oneBinding, k.ID, j.TitleKey); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if created && err == nil {
		s.wake(ctx)
	}
	return out, err
}

// activeJob is the title's queued, running or waiting job, or ErrNotFound.
func (s *Store) activeJob(ctx context.Context, tx *sql.Tx, keepID int64, key core.RatingKey) (Job, error) {
	return s.scanJob(tx.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? AND title_key=? AND status IN ('queued','running','waiting')`, keepID, key))
}

// SupersedeJob cancels exactly the version the caller observed and
// captures current settings and binding revisions for the replacement,
// which starts a batch of its own.
func (s *Store) SupersedeJob(ctx context.Context, old Job, kind JobKind) (Job, error) {
	return s.supersede(ctx, old, Job{Kind: kind, Batch: rand.Text()})
}

// supersede is SupersedeJob with the prepared successor next (kind, batch
// and, for a pick, its reason and exact release); its keep and title are
// old's.
func (s *Store) supersede(ctx context.Context, old Job, next Job) (Job, error) {
	next.KeepID, next.TitleKey = old.KeepID, old.TitleKey
	var out Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := lockKeep(ctx, tx, old.KeepID); err != nil {
			return err
		}
		st := s.WithTx(tx)
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err := changed(tx.ExecContext(ctx, cancelActive+`
 WHERE id=? AND keep_id=? AND title_key=? AND revision=? AND status IN ('queued','running','waiting')`, ms(at), old.ID, old.KeepID, old.TitleKey, old.Revision)); err != nil {
			return err
		}
		if next.Kind == JobRetry && old.InLine() {
			next.WaitingSince = old.WaitingSince
		}
		if next.Kind == JobUpgrade {
			out, err = st.addJob(ctx, next)
		} else {
			out, err = st.AddJob(ctx, next)
		}
		return err
	})
	if err == nil {
		s.wake(ctx)
	}
	return out, err
}

// cancelActive ends the jobs a WHERE clause selects.
const cancelActive = `UPDATE keep_jobs SET status='cancelled',park='',flag_at=NULL,wait_provider_id='',wait_account_fp='',selection_stop='',due_at=NULL,revision=revision+1,owner_node='',lease_until=0,updated_at=?`

func validateJob(j Job, now time.Time, recordedAdds int) error {
	if j.Status == JobRunning && (j.OwnerNode == "" || ms(j.LeaseUntil) <= ms(now)) {
		return fmt.Errorf("keep: missing owner or valid lease")
	}
	if !j.active() && j.Status != JobDone && j.Status != JobFailed && j.Status != JobCancelled {
		return fmt.Errorf("%w status", ErrInvalidJob)
	}
	// A late publication can take a job over the dispatch cap. Allow
	// closing it with the exact count already recorded.
	if j.Tried < 0 || j.Adds < 0 || j.Adds > MostTries && (j.active() || j.Adds != recordedAdds) {
		return fmt.Errorf("%w add count", ErrInvalidJob)
	}
	for _, a := range j.Attempts {
		if a.ReleaseID == "" || a.Outcome == "" {
			return fmt.Errorf("%w attempt", ErrInvalidJob)
		}
	}
	if !core.ValidKeepCoverage(j.Coverage) {
		return fmt.Errorf("%w coverage", ErrInvalidJob)
	}
	// Deadlines are stored in milliseconds from 1970 up to Passive.
	for _, t := range []time.Time{j.RetryAt, j.LeaseUntil, j.WaitUntil, j.WaitingSince, j.FlagAt, j.OthersUntil} {
		if !t.IsZero() && (ms(t) < 0 || ms(t) > ms(Passive)) {
			return fmt.Errorf("%w time", ErrInvalidJob)
		}
	}
	passive := j.Status == JobParked && ms(j.WaitUntil) >= ms(Passive)
	if passive != (j.Park == ParkEvidence || j.Park == ParkPermanent) || !passive && j.Park != "" {
		return fmt.Errorf("%w park", ErrInvalidJob)
	}
	known := j.Reason == ReasonUnverified || j.Reason == ReasonAwaitingAdd || j.Reason == ReasonAccountUnreadable || j.Reason == ReasonPicked || j.Reason == ReasonInvalidJob || j.Reason == ReasonFull || j.needless()
	slotWait := j.Reason == ReasonWaitingForSlot && j.Outcome == JobWaiting
	if !slices.Contains([]JobKind{JobAdd, JobRetry, JobPutBack, JobSeason, JobUpgrade}, j.Kind) || j.active() && !j.carries() || !slices.Contains(jobOutcomes, j.Outcome) || j.Reason != "" && !known && !slotWait && !slices.Contains(needNames[1:], j.Reason) {
		return fmt.Errorf("%w kind, outcome or reason", ErrInvalidJob)
	}
	return nil
}

// Job returns the progress saved for id.
func (s *Store) Job(ctx context.Context, id int64) (Job, error) {
	return s.scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`, id))
}

// UpdateJob writes j's progress if j.Revision is still current and returns
// j with its new revision; an older revision gets ErrStale.
func (s *Store) UpdateJob(ctx context.Context, j Job) (Job, error) {
	var out Job
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		if out, err = s.WithTx(tx).updateJob(ctx, j); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err != nil {
		return Job{}, err
	}
	s.wake(ctx)
	return out, nil
}

func (s *Store) updateJob(ctx context.Context, j Job) (Job, error) {
	// The revision predicate below fences this prefix check against both
	// other workers and a spent add published after a lease change.
	current, err := s.Job(ctx, j.ID)
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	}
	if err != nil {
		return Job{}, err
	}
	if current.Revision != j.Revision {
		return Job{}, ErrStale
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return Job{}, err
	}
	if _, ok := attemptsAfter(current.Attempts, j.Attempts, at); !ok {
		return Job{}, ErrStale
	}
	if j.Status == JobRunning && j.OwnerNode != "" && !j.LeaseUntil.IsZero() && ms(j.LeaseUntil) <= ms(at) {
		return Job{}, fmt.Errorf("keep: job lease expired: %w", ErrStale)
	}
	if !s.stepAt.IsZero() && (j.Status == JobQueued || j.Status == JobParked && j.Park == "") {
		again := j.LooksAgain()
		j.RetryAt, j.WaitUntil = s.afterWrite(j.RetryAt, at), s.afterWrite(j.WaitUntil, at)
		if again {
			j.ResumeRelease = WithAgainAt(j.ResumeRelease, j.WaitUntil)
		}
	}
	if err := validateJob(j, at, current.Adds); err != nil {
		return Job{}, err
	}
	now := ms(at)
	data, err := encodeAttempts(j.Attempts)
	if err != nil {
		return Job{}, err
	}
	owner := j.OwnerNode
	if j.Status != JobRunning {
		j.OwnerNode = ""
		j.LeaseUntil = time.Time{}
	}
	out, err := s.scanJob(s.db.QueryRowContext(ctx, `UPDATE keep_jobs SET adopting_hash=CASE WHEN status='running' THEN adopting_hash ELSE '' END,
 status=?,outcome=?,reason=?,adds=?,tried=?,attempts=?,retry_at=?,owner_node=?,lease_until=?,resume_release=?,wait_until=?,waiting_since=?,park=?,coverage=?,wait_provider_id=?,wait_account_fp=?,flag_at=NULLIF(CAST(? AS BIGINT),0),selection_stop=?,found=?,wait_need=?,wait_skip=?,others_until=?,due_at=?,revision=revision+1,updated_at=?
WHERE id=? AND revision=? AND adds<=? AND tried<=? AND status IN ('queued','running','waiting') AND (status<>'running' OR (owner_node=? AND lease_until>?)) RETURNING `+jobColumns,
		j.Status, j.Outcome, j.Reason, j.Adds, j.Tried, string(data), ms(j.RetryAt), j.OwnerNode, ms(j.LeaseUntil), j.ResumeRelease, ms(j.WaitUntil), ms(j.WaitingSince), j.Park, j.Coverage, j.WaitProviderID, j.WaitAccountFP, ms(j.FlagAt), j.SelectionStop, store.BoolInt(j.Found), j.WaitNeed, j.WaitSkip, ms(j.OthersUntil), dueAt(j), now, j.ID, j.Revision, j.Adds, j.Tried, owner, now))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrStale
	}
	// A lease renewal or a progress note changes neither.
	if err == nil && (out.Status != current.Status || out.Outcome != current.Outcome) {
		err = s.refreshNeeds(ctx, oneBinding, out.KeepID, out.TitleKey)
	}
	if err == nil && out.SelectionStop != "" {
		// A stop that sent nothing leaves the selection where the last
		// reading put it: with the job, which no longer has it.
		_, err = s.db.ExecContext(ctx, stopSelectionSQL, out.ID)
	}
	if err == nil && out.repairFailed() {
		err = s.repairEnded(ctx, out)
	}
	return out, err
}

const stopSelectionSQL = `UPDATE keep_dispatches SET state='` + DispatchSelecting + `' WHERE job_id=? AND state='` + DispatchResumeReady + `'`

// afterWrite moves a deadline the step set in its future but the write
// clock at has reached to just after the write.
func (s *Store) afterWrite(t, at time.Time) time.Time {
	if ms(t) > ms(s.stepAt) && ms(t) <= ms(at) {
		return time.UnixMilli(ms(at) + 1)
	}
	return t
}

// Jobs returns a keep's jobs, oldest first.
func (s *Store) Jobs(ctx context.Context, keepID int64) ([]Job, error) {
	return s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE keep_id=? ORDER BY id`, keepID)
}

// The due queries read only the partial index keep_jobs_due_at: rows with
// a deadline. Finished jobs, running leases and passive waits are absent.
const dueJobsSQL = `SELECT ` + jobColumns + ` FROM keep_jobs
WHERE due_at IS NOT NULL
ORDER BY due_at,id`

// limit ends a due query. The page size is written into the statement so a
// generic PostgreSQL plan reads the index in order instead of sorting.
func limit(n int) string { return ` LIMIT ` + strconv.Itoa(n) }

// A pass reads each page's job identities only; Advance reads and checks
// the whole row under lock when it claims one. The first page starts at
// the earliest deadline; later pages continue after the last (due_at,id),
// each one ordered read of the index keep_jobs_due_at. The pass stops at
// the first deadline after its own, in Go, so no statement bounds due_at
// from above: a generic PostgreSQL plan then reads the index in order
// instead of sorting a range.
//
// Each takes the condition of a rank, whose index is keep_jobs_rank, or "" for
// every job. An upgrade nobody pressed for is of rank 1, which every version of the
// server walks, and is no job of a list.
const (
	rankPeople = `rank=0 AND `
	rankLists  = `rank=1 AND NOT (kind='upgrade' AND batch='') AND `

	// dueUpgradesSQL are the upgrades nobody pressed for (Job.Automatic) that are due.
	// There can be many, for one that downloads or waits for its account holds up no other;
	// a pass does a few, so that its next one can begin with what came meanwhile.
	dueUpgradesSQL = `SELECT id,keep_id,revision FROM keep_jobs WHERE rank=1 AND kind='upgrade' AND batch='' AND due_at IS NOT NULL AND due_at<=? ORDER BY due_at,id LIMIT 4`

	duePeopleSQL = `SELECT id,revision,due_at FROM keep_jobs WHERE rank=0 AND due_at IS NOT NULL ORDER BY due_at,id`
)

func dueFirstSQL(rank string) string {
	return `SELECT id,keep_id,revision,due_at FROM keep_jobs
WHERE ` + rank + `due_at IS NOT NULL AND id<=?
ORDER BY due_at,id`
}

// PostgreSQL seeks the row-value comparison on the index.
func dueNextSQL(rank string) string {
	return `SELECT id,keep_id,revision,due_at FROM keep_jobs
WHERE ` + rank + `due_at IS NOT NULL AND (due_at,id)>(?,?) AND id<=?
ORDER BY due_at,id`
}

// SQLite cannot seek a row-value comparison past its first column, so
// it continues in two reads: the rest of the last deadline by id, then
// later deadlines. When many jobs share one deadline its statistics
// favour the table's id range, which walks finished history, so the
// first names the index.
func dueSameSQL(rank string) string {
	index := `keep_jobs_due_at`
	if rank != "" {
		index = `keep_jobs_rank`
	}
	return `SELECT id,keep_id,revision,due_at FROM keep_jobs INDEXED BY ` + index + `
WHERE ` + rank + `due_at IS NOT NULL AND due_at=? AND id>? AND id<=?
ORDER BY id`
}

func dueLaterSQL(rank string) string {
	return `SELECT id,keep_id,revision,due_at FROM keep_jobs
WHERE ` + rank + `due_at IS NOT NULL AND due_at>? AND id<=?
ORDER BY due_at,id`
}

// DueJobs returns runnable jobs, earliest deadline first, using the same
// database clock as lease recovery. Both the retry and wait deadlines must
// pass.
func (s *Store) DueJobs(ctx context.Context, n int) ([]Job, error) {
	if n <= 0 {
		return nil, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	jobs, err := s.jobs(ctx, dueJobsSQL+limit(n))
	if err != nil {
		return nil, err
	}
	// The read has no upper bound so it follows the index in order; it
	// stops at the first deadline still ahead.
	for i, j := range jobs {
		if d, ok := dueAt(j).(int64); ok && d > ms(now) {
			return jobs[:i], nil
		}
	}
	return jobs, nil
}

// WalkDueJobs fixes the deadline and upper ID for a finite pass and returns
// that deadline. Jobs are visited earliest deadline first, each as its ID,
// KeepID and Revision only: claim it with Advance, which reads the rest
// under lock. The cursor advances even on a failed claim, so neither a
// failing job nor work that becomes due during the pass can monopolize it.
// Each page closes its rows before visit runs.
//
// visit reports whether the job was claimed. Before each job of a person that is due,
// what somebody has just pressed for has its turn, and then one title of a list that is
// searched for (Between). While that list goes on a pass does one job of the others' lists.
// What is pressed for goes before each of these too.
//
// The jobs of titles people want come first, all that are due, and then those of
// titles only lists want. Before each of these the pass asks whether titles are to
// be let go that have left their lists (Departures), and once one was claimed,
// whether a job of a person is due that it has not visited as it is now. It ends if
// so: the next one begins with that. So a press waits for one job of a list at
// most, and every pass does one of these if it may. Upgrades that nobody pressed for
// come last, with the same questions before each: a pass that claimed anything else leaves
// them to the next one. Until the
// index for that is built all jobs are of one rank.
func (s *Store) WalkDueJobs(ctx context.Context, pageSize int, between Between, visit func(Job) (claimed bool, err error)) (time.Time, error) {
	now, _, err := s.WalkJobs(ctx, pageSize, between, func(j Job, _ bool) (bool, error) { return visit(j) }, nil)
	return now, err
}

// WalkJobs is WalkDueJobs with the titles that wait for an account (line.go), which it visits
// in line, those of each rank after the jobs of that rank that are due. Before each of them
// what has come due for people meanwhile goes, so a press waits for one job at most. And
// before an account is asked for the next of them goes what is Between.
func (s *Store) WalkJobs(ctx context.Context, pageSize int, between Between, visit func(j Job, inLine bool) (claimed bool, err error), line LineFunc) (now time.Time, left LineLeft, err error) {
	if pageSize <= 0 {
		return time.Time{}, left, nil
	}
	if now, err = s.DatabaseTime(ctx); err != nil {
		return time.Time{}, left, err
	}
	var last int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM keep_jobs`).Scan(&last); err != nil {
		return now, left, err
	}
	if ok, err := s.applied(ctx, "keep", listStep, listRankStep); err != nil {
		return now, left, err
	} else if !ok {
		return now, left, s.walkDue(ctx, "", now, last, pageSize, func(j Job) error { _, err := visit(j, false); return err })
	}
	busy := false // a job was claimed
	var b turns
	visited := map[int64]int64{} // people's jobs, by their revision; soon only those that are due still
	people := func(j Job, inLine bool) (bool, error) {
		visited[j.ID] = j.Revision
		claimed, err := visit(j, inLine)
		busy, b.ran = busy || claimed, b.ran || claimed
		return claimed, err
	}
	b = turns{Between: between, s: s, visit: func(j Job) (bool, error) { return people(j, false) }, went: map[int64]bool{}}
	if err := s.walkDue(ctx, rankPeople, now, last, pageSize, func(j Job) error {
		if b.went[j.ID] {
			return nil
		}
		over, err := b.next(ctx, j)
		if err == nil && !over {
			_, err = people(j, false)
		}
		return err
	}); err != nil {
		return now, left, err
	}
	if !b.listed {
		if err := b.title(ctx); err != nil {
			return now, left, err
		}
	}
	errOver := errors.New("something comes before the next job")
	pressed := func() error {
		due, err := s.peopleDue(ctx)
		if err != nil {
			return err
		}
		for id, revision := range due {
			if at, met := visited[id]; !met || at != revision {
				return errOver
			}
		}
		if len(due) > stuckPeople {
			return errOver
		}
		visited = due
		return nil
	}
	over := func(err error) error {
		if errors.Is(err, errOver) {
			return nil // that is due, and the next pass begins with it
		}
		return err
	}
	had := map[int64]bool{} // of the line
	if line != nil {
		first := true
		if err := s.walkLine(ctx, 0, b.before(line, func(ctx context.Context) error { _, err := b.next(ctx, Job{}); return err }), had, &left, func(j Job) error {
			if !first {
				if err := pressed(); err != nil {
					return err
				}
			}
			first = false
			_, err := people(j, true)
			return err
		}); err != nil || left.Again {
			return now, left, over(err)
		}
	}
	if len(b.went) > 0 || len(visited) > 0 { // during the last step
		if err := b.presses(ctx); err != nil {
			return now, left, err
		}
	}
	met, done := false, false // one was visited, and one was claimed
	one := func(j Job, inLine bool) error {
		if !inLine && b.went[j.ID] {
			return nil
		}
		if leaving, err := s.Departures(ctx); err != nil || leaving {
			return cmp.Or(err, errOver)
		}
		if done && between.More != nil && between.More() {
			return errOver
		}
		if done {
			if err := pressed(); err != nil {
				return err
			}
			if line != nil {
				if _, ok, _, err := line(ctx, 0, had); err != nil || ok {
					left.Again = ok
					return cmp.Or(err, errOver)
				}
			}
		}
		if !inLine && (met || !b.begun) { // else it was looked for right before
			if err := b.presses(ctx); err != nil || b.went[j.ID] {
				return err
			}
		}
		met = true
		claimed, err := visit(j, inLine)
		done = done || claimed
		return err
	}
	err = s.walkDue(ctx, rankLists, now, last, pageSize, func(j Job) error { return one(j, false) })
	if err == nil && line != nil {
		err = s.walkLine(ctx, 1, b.before(line, b.presses), had, &left, func(j Job) error { return one(j, true) })
	}
	if err == nil && !busy && !done {
		err = s.walkUpgrades(ctx, now, last, func(j Job) error {
			if err := one(j, false); err != nil {
				return err
			}
			return b.presses(ctx)
		})
	}
	return now, left, over(err)
}

// walkUpgrades visits the upgrades nobody pressed for that were due at now.
func (s *Store) walkUpgrades(ctx context.Context, now time.Time, last int64, visit func(Job) error) error {
	var due []Job
	if err := s.each(ctx, dueUpgradesSQL, func(rows *sql.Rows) error {
		var j Job
		err := rows.Scan(&j.ID, &j.KeepID, &j.Revision)
		if j.ID <= last { // not one made since the pass began
			due = append(due, j)
		}
		return err
	}, ms(now)); err != nil {
		return err
	}
	for _, j := range due {
		if err := visit(j); err != nil {
			return err
		}
	}
	return nil
}

// stuckPeople is the most jobs of people that a pass goes past to those of lists
// although they are due still: such that no claim could take. With more it does one
// job of a list.
const stuckPeople = 64

// peopleDue are the first jobs of people that are due now, with their revisions, one
// more than stuckPeople at most.
func (s *Store) peopleDue(ctx context.Context) (map[int64]int64, error) {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	due := map[int64]int64{}
	return due, s.each(ctx, duePeopleSQL+limit(stuckPeople+1), func(rows *sql.Rows) error {
		var id, revision, at int64
		err := rows.Scan(&id, &revision, &at)
		if at <= ms(now) {
			due[id] = revision
		}
		return err
	})
}

// walkDue visits the jobs that were due at now, of the rank that rank selects.
func (s *Store) walkDue(ctx context.Context, rank string, now time.Time, last int64, pageSize int, visit func(Job) error) error {
	after, afterID, started := int64(0), int64(0), false
	for {
		var err error
		var jobs []Job
		var due []int64
		read := func(query string, args ...any) error {
			rows, err := s.db.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var j Job
				var d int64
				if err := rows.Scan(&j.ID, &j.KeepID, &j.Revision, &d); err != nil {
					return err
				}
				jobs, due = append(jobs, j), append(due, d)
			}
			return rows.Err()
		}
		switch {
		case !started:
			err = read(dueFirstSQL(rank)+limit(pageSize), last)
		case store.DialectOf(s.pool) == store.Postgres:
			err = read(dueNextSQL(rank)+limit(pageSize), after, afterID, last)
		default:
			err = read(dueSameSQL(rank)+limit(pageSize), after, afterID, last)
			if err == nil && len(jobs) < pageSize {
				err = read(dueLaterSQL(rank)+limit(pageSize-len(jobs)), after, last)
			}
		}
		if err != nil {
			return err
		}
		for i, j := range jobs {
			if due[i] > ms(now) {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := visit(j); err != nil {
				return err
			}
			after, afterID, started = due[i], j.ID, true
		}
		if len(jobs) < pageSize {
			return nil
		}
	}
}

// Deadlines is what the runner reads after a pass: whether a job is due or
// a running lease has run out at the database time Now, and the earliest
// job deadline or lease after Now (zero for none), which it sleeps until.
type Deadlines struct {
	Flag time.Time // earliest account wait still to flag
	Now  time.Time
	// Next is the earliest job deadline or lease after Now.
	Next time.Time
	// Due: a job deadline is at or before Now. Expired: a running lease is.
	Due, Expired bool
	// Survived: a lease is at or before the time the recovery compared
	// leases with. Fell: a job deadline after the walk's time, or a lease
	// after the recovery's, is at or before Now: it fell due during the
	// turn.
	Survived, Fell bool
}

// The deadline reads, each one seek on its partial index (keep_jobs_due_at,
// keep_jobs_lease). The later ones continue after a database time, given as
// an SQL expression; the row value keeps a generic PostgreSQL plan on the
// index in order.
const (
	pendingFlag      = `flag_at IS NOT NULL AND status='waiting' AND outcome='waiting'`
	earliestFlagSQL  = `SELECT flag_at FROM keep_jobs WHERE ` + pendingFlag + ` ORDER BY flag_at,id LIMIT 1`
	dueFlagsSQL      = `SELECT id,keep_id,revision FROM keep_jobs WHERE ` + pendingFlag + ` AND flag_at<=? ORDER BY flag_at,id LIMIT 64`
	earliestDueSQL   = `SELECT due_at FROM keep_jobs WHERE due_at IS NOT NULL ORDER BY due_at,id LIMIT 1`
	earliestLeaseSQL = `SELECT lease_until FROM keep_jobs WHERE status='running' ORDER BY lease_until,id LIMIT 1`
	maxID            = `9223372036854775807`
)

func nextDueSQL(after string) string {
	return `SELECT due_at FROM keep_jobs WHERE due_at IS NOT NULL AND (due_at,id)>(` + after + `,` + maxID + `) ORDER BY due_at,id LIMIT 1`
}

func nextLeaseSQL(after string) string {
	return `SELECT lease_until FROM keep_jobs WHERE status='running' AND (lease_until,id)>(` + after + `,` + maxID + `) ORDER BY lease_until,id LIMIT 1`
}

// deadlinesSQL is NextDeadlines' one statement: the database time, then
// the earliest job deadline and lease, the earliest of each after the
// walk's and the recovery's times (c.w, c.r), and after the database time.
// clock is the database time's SQL expression.
func deadlinesSQL(clock string) string {
	return `WITH c(now,w,r) AS (SELECT ` + clock + `,CAST(? AS BIGINT),CAST(? AS BIGINT))
SELECT c.now,(` + earliestDueSQL + `),(` + earliestLeaseSQL + `),(` + nextDueSQL("COALESCE(c.w,c.now)") + `),(` + nextLeaseSQL("COALESCE(c.r,c.now)") + `),(` + nextDueSQL("c.now") + `),(` + nextLeaseSQL("c.now") + `),(` + earliestFlagSQL + `) FROM c`
}

// NextDeadlines reads the database time once and, in the same statement,
// the deadlines a runner's turn decides on (see Deadlines). walked is the
// time the walk compared job deadlines with and recovered the time the
// recovery compared leases with; zero means the read's own time.
func (s *Store) NextDeadlines(ctx context.Context, walked, recovered time.Time) (Deadlines, error) {
	clock, args, err := s.clockSQL(ctx)
	if err != nil {
		return Deadlines{}, err
	}
	anchor := func(t time.Time) any {
		if t.IsZero() {
			return nil
		}
		return ms(t)
	}
	args = append(args, anchor(walked), anchor(recovered))
	var now int64
	var due, lease, fellDue, fellLease, nextDue, nextLease, flag sql.NullInt64
	err = s.db.QueryRowContext(ctx, deadlinesSQL(clock), args...).Scan(&now, &due, &lease, &fellDue, &fellLease, &nextDue, &nextLease, &flag)
	if err != nil {
		return Deadlines{}, err
	}
	r := now
	if !recovered.IsZero() {
		r = ms(recovered)
	}
	d := Deadlines{Now: time.UnixMilli(now), Flag: fromMS(flag.Int64),
		Due: due.Valid && due.Int64 <= now, Expired: lease.Valid && lease.Int64 <= now,
		Survived: lease.Valid && lease.Int64 <= r,
		Fell:     fellDue.Valid && fellDue.Int64 <= now || fellLease.Valid && fellLease.Int64 <= now}
	for _, n := range []sql.NullInt64{nextDue, nextLease} {
		if n.Valid && (d.Next.IsZero() || n.Int64 < d.Next.UnixMilli()) {
			d.Next = time.UnixMilli(n.Int64)
		}
	}
	return d, nil
}

// LeaseDeadlines is NextDeadlines without the jobs' own deadlines, for a
// leader that starts no job: only a lease that runs out is still its work.
func (s *Store) LeaseDeadlines(ctx context.Context, recovered time.Time) (Deadlines, error) {
	clock, args, err := s.clockSQL(ctx)
	if err != nil {
		return Deadlines{}, err
	}
	var now int64
	var lease, next sql.NullInt64
	err = s.db.QueryRowContext(ctx, `WITH c(now) AS (SELECT `+clock+`) SELECT c.now,(`+earliestLeaseSQL+`),(`+nextLeaseSQL("c.now")+`) FROM c`, args...).Scan(&now, &lease, &next)
	if err != nil {
		return Deadlines{}, err
	}
	d := Deadlines{Now: time.UnixMilli(now), Next: fromMS(next.Int64), Expired: lease.Valid && lease.Int64 <= now}
	d.Survived = lease.Valid && lease.Int64 <= ms(recovered)
	d.Fell = d.Expired && !d.Survived
	return d, nil
}

// FlagAccountWaits lets the leader advance one page without claiming
// anything. Return the page size on progress, zero when nothing moved.
func (s *Store) FlagAccountWaits(ctx context.Context, at time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, dueFlagsSQL, ms(at))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var page []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.KeepID, &j.Revision); err != nil {
			return 0, err
		}
		page = append(page, j)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	progress := 0
	for _, expected := range page {
		_, err := s.Advance(ctx, expected, s.leader, s.epoch, func(_ *Store, j Job, now time.Time, current bool) (Job, error) {
			if !current {
				j.Status = JobCancelled
			}
			j.SetAccountWait(j.WaitProviderID, j.WaitAccountFP, j.WaitNeed, now, time.Time{})
			return j, nil
		})
		if errors.Is(err, ErrInvalidJob) {
			var closed bool
			closed, err = s.CloseInvalid(ctx, expected.ID, expected.Revision)
			if err == nil && !closed {
				continue
			}
		}
		if errors.Is(err, ErrStale) || errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		progress++
	}
	if progress > 0 {
		return len(page), nil
	}
	return 0, nil
}

// AsLeader returns a view of s whose recoveries (Requeue, RequeueExpired,
// RequeueParked, CloseInvalid and Unblock) commit only while node still holds the
// cluster leadership epoch, as Advance does, and return ErrNotLeader
// otherwise. Epoch zero (a single node) has no fence there. The dispatch
// gates (BeginDispatch, BindSelection, SettleDispatch) take the view's
// node and epoch in place of the caller's, and with epoch zero pass only
// while no node leads (no cluster_leader row).
func (s *Store) AsLeader(node string, epoch int64) *Store {
	v := *s
	v.leader, v.epoch = node, epoch
	return &v
}

// fenced runs fn in a transaction that commits only while the leadership
// epoch of an AsLeader view is current. The rows fn wrote are locked before
// the leadership row, the order Advance uses.
func (s *Store) fenced(ctx context.Context, fn func(*Store) (int64, error)) (int, error) {
	var n int64
	err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		var err error
		n, err = fn(s.WithTx(tx))
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// WithLeaderTx commits fn only while this store's leader view is current.
func (s *Store) WithLeaderTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return checkLeader(ctx, tx, s.pool, s.leader, s.epoch)
	})
}

// checkLeader passes while node holds epoch. A step-down keeps the row at
// its epoch with no node, which leads nobody: a view with no node never
// passes.
func checkLeader(ctx context.Context, tx *sql.Tx, pool *sql.DB, node string, epoch int64) error {
	if epoch == 0 {
		return nil
	}
	if node == "" {
		return ErrNotLeader
	}
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM cluster_leader WHERE id=1 AND epoch=? AND node_id=?`+store.ForUpdate(store.DialectOf(pool)), epoch, node).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotLeader
	}
	return err
}

// Requeue recovers this node after restart and any expired foreign leases.
// Only call it once this node's earlier workers have stopped.
func (s *Store) Requeue(ctx context.Context, node string) (int, error) {
	n, _, err := s.RequeueAt(ctx, node)
	return n, err
}

// RequeueAt is Requeue, and returns the database time it compared leases
// with.
func (s *Store) RequeueAt(ctx context.Context, node string) (int, time.Time, error) {
	if node == "" {
		return 0, time.Time{}, fmt.Errorf("keep: missing node")
	}
	var at time.Time
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		n, t, err := st.requeue(ctx, node)
		at = t
		return n, err
	})
	return n, at, err
}

// RequeueExpired recovers jobs whose lease has expired, including while
// local workers run.
func (s *Store) RequeueExpired(ctx context.Context) (int, error) {
	n, _, err := s.RequeueExpiredAt(ctx)
	return n, err
}

// RequeueExpiredAt is RequeueExpired, and returns the database time it
// compared leases with.
func (s *Store) RequeueExpiredAt(ctx context.Context) (int, time.Time, error) {
	var at time.Time
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		n, t, err := st.requeue(ctx, "")
		at = t
		return n, err
	})
	return n, at, err
}

// A change treats a parked job as the runner treats a job in a timed wait
// whose revisions it changed:
//
//   - a leadership start, a settings change or a rekey keeps the job's own
//     intent and nothing else replaces it: the change releases its
//     permanent park, due now, with the current settings revision (and,
//     for a rekey, the binding revisions the rekey wrote), so the claim
//     runs it again instead of cancelling it;
//   - a binding or an unbinding of its title makes it obsolete, and the
//     caller owns what follows: the change cancels the permanent park in
//     its own transaction (cancelParked).
//
// Only a waiting job is ever released or cancelled: a superseded or
// finished one never comes back. Evidence waits are left as they are:
// only evidence or a successor ends them.
// The release* predicates pick the jobs; parkedSQL locks them first, in
// the lock order of locks.go, and both read the partial index
// keep_jobs_parked. The updates then change only the locked IDs (byIDs).
const (
	parkedSQL      = `SELECT id FROM keep_jobs WHERE status='waiting' AND park='permanent'`
	releaseSet     = `UPDATE keep_jobs SET park='',wait_until=0,due_at=retry_at,keep_revision=(SELECT revision FROM keep_titles WHERE id=keep_jobs.keep_id),`
	releaseBinding = `binding_revision=(SELECT revision FROM keep_bindings b WHERE b.keep_id=keep_jobs.keep_id AND b.title_key=keep_jobs.title_key),`
	releaseWhere   = `revision=revision+1,updated_at=? WHERE status='waiting' AND park='permanent' AND id`
	releaseSQL     = releaseSet + releaseWhere
	releaseRekey   = releaseSet + releaseBinding + releaseWhere
	releaseKeep    = `keep_id=?`
	releaseHold    = `(keep_id,title_key) IN (SELECT keep_id,title_key FROM keep_bindings WHERE hold_id=?)`
	titleParkSQL   = parkedSQL + ` AND keep_id=? AND title_key=?`
	cancelSQL      = `UPDATE keep_jobs SET status='cancelled',park='',flag_at=NULL,wait_provider_id='',wait_account_fp='',selection_stop='',due_at=NULL,revision=revision+1,updated_at=? WHERE status='waiting' AND id`
)

// RequeueParked releases every permanent park when the runner starts
// leading: each gets one new attempt per start.
func (s *Store) RequeueParked(ctx context.Context) (int, error) {
	return s.fenced(ctx, func(st *Store) (int64, error) {
		ids, err := st.lockParked(ctx, "")
		if err != nil {
			return 0, err
		}
		return st.byIDs(ctx, releaseSQL, ids)
	})
}

// Jobs that parked because no account here takes Keep adds wait a timed
// six hours (outcome JobAddsOff, no park class). addsOffSQL picks those
// whose wait is still ahead of them and later than their retry time from
// the due index, which holds only queued and timed waits, never history
// or passive waits; SQLite names the index, as its statistics can favour
// the table when many timed waits lie ahead. wakeAddsOffSQL ends the wait
// of the locked ones: they are due at their retry time (due_at as dueAt
// computes it with no wait), and keep their outcome, reason and pick for
// the run that follows.
//
// Both also take the jobs that wait for an account that cannot be read,
// whose retry time ends with the wait: it is the pause of the account as it
// was. A pick's reason does not say what it waits for, so every waiting pick
// is taken but one that waits for its file selection or for a full account.
func addsOffSQL(d store.Dialect) string {
	from := `keep_jobs`
	if d != store.Postgres {
		from += ` INDEXED BY keep_jobs_due_at`
	}
	return `SELECT id FROM ` + from + ` WHERE due_at>? AND status='waiting' AND park='' AND ` + wokenJobs
}

const (
	wokenJobs = `(outcome='adds-off' AND due_at>retry_at OR outcome='waiting' AND selection_stop='' AND wait_account_fp='' AND reason IN ('account-unreadable','picked'))`

	wakeAddsOffSQL = `UPDATE keep_jobs SET wait_until=0,retry_at=CASE WHEN outcome='adds-off' THEN retry_at ELSE 0 END,due_at=CASE WHEN outcome='adds-off' THEN retry_at ELSE 0 END,revision=revision+1,updated_at=? WHERE status='waiting' AND park='' AND ` + wokenJobs + ` AND id`
)

// WakeAddsOff ends the wait of every job parked because Keep adds were
// off here, or because an account could not be read. The runner calls it when it starts leading or the provider
// accounts changed, and only while an account here takes Keep adds.
func (s *Store) WakeAddsOff(ctx context.Context) (int, error) {
	return s.fenced(ctx, func(st *Store) (int64, error) {
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		ids, err := st.lockIDs(ctx, addsOffSQL(store.DialectOf(s.pool)), ms(at))
		if err != nil {
			return 0, err
		}
		return st.byIDs(ctx, wakeAddsOffSQL, ids)
	})
}

// lockParked locks the permanent parks matching where (all of them when
// where is empty) and returns their IDs for the change's update.
func (s *Store) lockParked(ctx context.Context, where string, args ...any) ([]int64, error) {
	if where != "" {
		where = " AND " + where
	}
	return s.lockIDs(ctx, parkedSQL+where, args...)
}

// lockTitlePark locks the title's permanent park, if any, for cancelParked.
func (s *Store) lockTitlePark(ctx context.Context, keepID int64, title core.RatingKey) ([]int64, error) {
	return s.lockIDs(ctx, titleParkSQL, keepID, title)
}

// lockIDs is the one way to lock several jobs: query selects their IDs,
// and they are locked in ascending ID order (locks.go).
func (s *Store) lockIDs(ctx context.Context, query string, args ...any) ([]int64, error) {
	q := query + ` ORDER BY id` + store.ForUpdate(store.DialectOf(s.pool))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// releaseParked releases the parks a rekey's lockParked returned, with the
// binding revisions the rekey wrote, which can make a stale job current.
func (s *Store) releaseParked(ctx context.Context, ids []int64) error {
	if _, err := s.byIDs(ctx, releaseRekey, ids); err != nil {
		return err
	}
	return s.refreshJobs(ctx, ids)
}

// cancelParked cancels the parked jobs lockTitlePark returned.
func (s *Store) cancelParked(ctx context.Context, ids []int64) error {
	_, err := s.byIDs(ctx, cancelSQL, ids)
	return err
}

// byIDs runs update, which ends in "id" and takes the time first, on the
// jobs lockIDs returned, a bounded list of IDs per statement, and returns
// how many rows it changed.
func (s *Store) byIDs(ctx context.Context, update string, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, err
	}
	var n int64
	for part := range slices.Chunk(ids, 256) {
		args := []any{ms(at)}
		for _, id := range part {
			args = append(args, id)
		}
		res, err := s.db.ExecContext(ctx, update+` IN (?`+strings.Repeat(`,?`, len(part)-1)+`)`, args...)
		if err != nil {
			return 0, err
		}
		m, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		n += m
	}
	return n, nil
}

// CloseInvalid ends a due job that no claim can accept (ErrInvalidJob) as
// failed, with ReasonInvalidJob and the exhausted outcome. Its title shows
// as needing the owner, unless a playable binding shows it ready, and the
// owner's Retry starts a successor. Its other stored progress stays as it
// is for diagnosis. It changes only the revision the caller read and
// reports whether it did.
func (s *Store) CloseInvalid(ctx context.Context, id, revision int64) (bool, error) {
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		return st.closeInvalid(ctx, id, revision)
	})
	return n > 0, err
}

func (s *Store) closeInvalid(ctx context.Context, id, revision int64) (int64, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, err
	}
	n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_jobs SET status='failed',outcome=?,reason=?,park='',flag_at=NULL,wait_provider_id='',wait_account_fp='',selection_stop='',due_at=NULL,owner_node='',lease_until=0,revision=revision+1,updated_at=?
 WHERE id=? AND revision=? AND status IN ('queued','waiting')`, JobExhausted, ReasonInvalidJob, ms(at), id, revision))
	if err != nil || n == 0 {
		return n, err
	}
	if err := s.refreshJobs(ctx, []int64{id}); err != nil {
		return n, err
	}
	j, err := s.Job(ctx, id)
	if j.Kind == JobPutBack && (err == nil || errors.Is(err, ErrInvalidJob)) {
		err = s.repairEnded(ctx, j)
	}
	if errors.Is(err, ErrInvalidJob) {
		err = nil
	}
	return n, err
}

// Unblocked is what Unblock found for a due job its claim refused.
type Unblocked uint8

const (
	// StillDue: nothing here explains the refusal, or the job changed
	// since the walk read it and is still due (its writer woke the runner).
	StillDue Unblocked = iota
	// Moved: Unblock closed the job or changed its deadline.
	Moved
	// Gone: the job holds no deadline any more. An Unkeep removed it, or a
	// writer finished, cancelled or parked it since the walk read it; that
	// writer woke the runner, and nothing is left to retry.
	Gone
)

// Unblock is the runner's answer to a due job its claim refused or failed
// on: it takes the job out of what is due now, so the runner does not meet
// it again without a change. A queued or waiting job that no write could
// store (ErrInvalidJob) is closed as CloseInvalid does; a job that is not
// queued or timed-waiting loses its deadline; any other job is given the
// deadline its own retry and wait times state, when that is still ahead.
// It changes only the revision the caller read.
func (s *Store) Unblock(ctx context.Context, id, revision int64) (Unblocked, error) {
	var found Unblocked
	_, err := s.fenced(ctx, func(st *Store) (int64, error) {
		found = StillDue
		var current int64
		var due sql.NullInt64
		err := st.db.QueryRowContext(ctx, `SELECT revision,due_at FROM keep_jobs WHERE id=?`+store.ForUpdate(store.DialectOf(st.pool)), id).Scan(&current, &due)
		switch {
		case errors.Is(err, sql.ErrNoRows) || err == nil && !due.Valid:
			found = Gone
			return 0, nil
		case err != nil || current != revision:
			return 0, err
		}
		j, err := s.scanJob(st.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE id=?`, id))
		if err != nil && !errors.Is(err, ErrInvalidJob) {
			return 0, err
		}
		at, clockErr := st.DatabaseTime(ctx)
		if clockErr != nil {
			return 0, clockErr
		}
		var n int64
		if (j.Status == JobQueued || j.Status == JobParked) && (err != nil || errors.Is(validateJob(j, at, j.Adds), ErrInvalidJob)) {
			n, err = st.closeInvalid(ctx, id, revision)
		} else if d, ok := dueAt(j).(int64); !ok || d > ms(at) {
			n, err = changedRows(st.db.ExecContext(ctx, `UPDATE keep_jobs SET due_at=? WHERE id=? AND revision=?`, dueAt(j), id, revision))
		}
		if n > 0 {
			found = Moved
		}
		return n, err
	})
	if err != nil {
		return StillDue, err
	}
	return found, nil
}

func changedRows(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// The lease recoveries lock the running jobs they return to the queue in
// ascending ID order (lockIDs): a node's own jobs at its restart together
// with every expired lease, or the expired leases alone, read from the
// partial indexes of running jobs (keep_jobs_owner, keep_jobs_lease). The
// update then changes the locked IDs only. A queued job is due at its retry
// deadline, as dueAt says. Its outcome, and so job_need, stays as it was.
const (
	runningSQL     = `SELECT id FROM keep_jobs WHERE status='running' AND `
	requeueStart   = `(owner_node=? OR lease_until<=?)`
	requeueExpired = `lease_until<=?`
	requeueSQL     = `UPDATE keep_jobs SET status='queued',due_at=retry_at,owner_node='',lease_until=0,revision=revision+1,updated_at=? WHERE status='running' AND id`
)

// requeue returns node's own running jobs and every expired lease to the
// queue, or the expired leases alone when node is empty, and the database
// time it compared leases with.
func (s *Store) requeue(ctx context.Context, node string) (int64, time.Time, error) {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, at, err
	}
	var ids []int64
	if node != "" {
		ids, err = s.lockIDs(ctx, runningSQL+requeueStart, node, ms(at))
	} else {
		ids, err = s.lockIDs(ctx, runningSQL+requeueExpired, ms(at))
	}
	if err != nil {
		return 0, at, err
	}
	n, err := s.byIDs(ctx, requeueSQL, ids)
	return n, at, err
}

func (s *Store) jobs(ctx context.Context, query string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := s.scanJob(rows)
		// One unreadable attempt list does not hide the other jobs; the
		// runner closes the job, with a warning, when it is due.
		if err != nil && !errors.Is(err, ErrInvalidJob) {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// BatchProgress is a batch's counts: jobs, jobs finished (done, failed or
// cancelled) and adds sent.
func (s *Store) BatchProgress(ctx context.Context, batch string) (Progress, error) {
	var p Progress
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),
 COALESCE(SUM(CASE WHEN status IN ('done','failed','cancelled') THEN 1 ELSE 0 END),0),
 COALESCE(SUM(adds),0) FROM keep_jobs WHERE batch=?`, batch).Scan(&p.Total, &p.Finished, &p.Adds)
	return p, err
}

// recordAdd is called with the job locked. Even a superseded worker may
// have spent an add. Charge the original job without reviving it.
func recordAdd(ctx context.Context, tx *sql.Tx, j Job, h Hold, at time.Time) error {
	id := h.ReleaseID
	if id == "" {
		id = h.ContentKey
	}
	a := Attempt{ReleaseID: id, Outcome: "added"}
	if h.Protocol == core.ProtocolTorrent {
		a.Content = h.ContentKey
	}
	j = addAttempt(j, a)
	data, err := encodeAttempts(j.Attempts)
	if err != nil {
		return err
	}
	return changed(tx.ExecContext(ctx, `UPDATE keep_jobs SET adds=adds+1,tried=?,attempts=?,revision=revision+1,updated_at=? WHERE id=?`, j.Tried, string(data), ms(at), j.ID))
}

// addAttempt appends a to j's history, counting its release as tried the
// first time it appears there.
func addAttempt(j Job, a Attempt) Job {
	if !slices.ContainsFunc(j.Attempts, func(o Attempt) bool { return o.about(a.ReleaseID, a.Content) }) {
		j.Tried++
	}
	j.Attempts = append(slices.Clone(j.Attempts), a)
	return j
}

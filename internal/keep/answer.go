package keep

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A person's Search for a film that is not out at home yet is one search. Once a
// source has answered it, the job's resume record has what it found under
// "answer", best first, and the job goes on with that instead of a search of its
// own. The matcher's own record beside it changes with every step.
//
// Any other job has one only while it waits for another version (OthersUntil): "answer_lent"
// says so. It lasts as long as what the job waits for is on its way, by an open add or because
// an account still loads it: any other end of a step takes it away (DropLent). A job without a
// try left, which searches no more, has it to its end: for that, and for an NZB that nobody could prove. A title that gets
// another profile has another job.

// record is what the resume record says beside what is the matcher's own.
type record struct {
	Answer json.RawMessage `json:"answer"`
	Lent   bool            `json:"answer_lent"`
	Spared json.RawMessage `json:"spared"` // sparedField
}

func readRecord(of string) (r record) {
	if of == "" || json.Unmarshal([]byte(of), &r) != nil {
		return record{}
	}
	return r
}

// Answer is what the search a person asked for found; ok is false while no
// source has answered it.
func (j Job) Answer() (found []Pick, ok bool) {
	r := readRecord(j.ResumeRelease)
	if r.Answer == nil || json.Unmarshal(r.Answer, &found) != nil {
		return nil, false
	}
	return found, true
}

// Lent reports whether the job has its answer only for a time, as said above.
func (j Job) Lent() bool { return readRecord(j.ResumeRelease).Lent }

// NoteAnswer writes down, before anything is done with it, what the search j's
// person asked for found. The job's worker goes on with its revision, and one that the job was
// taken from meanwhile writes nothing. spared: it was a list's, and a source was left out of it
// to spare it for people.
func (s *Store) NoteAnswer(ctx context.Context, j Job, found []Pick, spared bool) error {
	record := WithAnswer(j.ResumeRelease, found, false)
	if spared {
		record = WithSpared(record)
	}
	return changed(s.db.ExecContext(ctx, `UPDATE keep_jobs SET resume_release=? WHERE id=? AND status='running' AND owner_node=?`, record, j.ID, j.OwnerNode))
}

// sparedField is there beside an answer that a list had without one of the sources.
const sparedField = "spared"

// dropSpared takes such an answer from these jobs, which are looked at now: whoever a person
// waits for asks anew.
func (s *Store) dropSpared(ctx context.Context, jobs []int64) error {
	had, err := s.jobs(ctx, `SELECT `+jobColumns+` FROM keep_jobs WHERE resume_release LIKE '%"`+sparedField+`":1%' AND id IN (`+marks(len(jobs))+`)`, anys(jobs)...)
	if err != nil {
		return err
	}
	for _, j := range had {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_jobs SET resume_release=?,due_at=CASE WHEN status='waiting' AND park='' THEN retry_at ELSE due_at END,wait_until=CASE WHEN status='waiting' AND park='' THEN 0 ELSE wait_until END WHERE id=?`, record{}.answers(j.ResumeRelease), j.ID); err != nil {
			return err
		}
	}
	return nil
}

// KeepAnswer is the resume record next with the answer that old has, and what that went without.
func KeepAnswer(old, next string) string {
	r := readRecord(old)
	if old == next || r.Answer == nil {
		return next
	}
	return r.answers(next)
}

// WithAnswer is the resume record with that answer in place of any.
func WithAnswer(of string, found []Pick, lent bool) string {
	b, _ := json.Marshal(append([]Pick{}, found...))
	return record{Answer: b, Lent: lent}.answers(of)
}

// WithSpared is the record whose answer went without a source, to spare it for people (NoteAnswer).
func WithSpared(of string) string { return withField(of, sparedField, json.RawMessage("1")) }

// DropLent is the record without an answer that was only lent.
func DropLent(of string) string {
	if readRecord(of).Lent {
		return record{}.answers(of)
	}
	return of
}

func (r record) answers(of string) string {
	var lent json.RawMessage
	if r.Lent {
		lent = json.RawMessage("true")
	}
	return withField(withField(withField(of, "answer_lent", lent), sparedField, r.Spared), "answer", r.Answer)
}

// A search that comes to nothing while a source is missing is repeated once, when that
// source can be asked. The job's resume record has the time of that look under "again",
// and only the end of a step writes it. While the time is still to come the look is too.
// Once it is past the round has had it, and the title's next search is at its own time.

// AgainAt is that time, zero without one, and WithAgainAt is the record with it.
func AgainAt(record string) time.Time {
	var r struct {
		Again int64 `json:"again"`
	}
	if record == "" || json.Unmarshal([]byte(record), &r) != nil {
		return time.Time{}
	}
	return fromMS(r.Again)
}

func WithAgainAt(record string, at time.Time) string {
	switch {
	case !at.IsZero():
		return withField(record, "again", json.RawMessage(strconv.FormatInt(at.UnixMilli(), 10)))
	case !AgainAt(record).IsZero():
		return withField(record, "again", nil)
	}
	return record
}

// MayLook reports whether a search of j that ended at now can be repeated at that time,
// for a source that was missing: the round has not had its look, and the job is not
// looked at by then anyway.
func (j Job) MayLook(at, next, now time.Time) bool {
	had := AgainAt(j.ResumeRelease)
	return !at.IsZero() && !at.After(next) && (had.IsZero() || had.After(now))
}

// NextSearch is when the title of j is searched for next after a search that found
// nothing at now, and since when it finds nothing (NoReleaseWait). Searches that no source
// answers (nobody) wait as those that find nothing, and the count begins anew with the
// first answer after them: until then nobody has said that there is nothing. An upgrade
// has its day.
func (j Job) NextSearch(listOnly, nobody bool, now time.Time) (since, next time.Time) {
	if j.Kind == JobUpgrade {
		return now, j.UpgradeUntil()
	}
	if since = j.WaitingSince; since.IsZero() || j.Outcome != JobNoRelease || !nobody && unanswered(j.ResumeRelease) {
		since = now // or it was counted from another kind of wait
	}
	return since, now.Add(NoReleaseWait(listOnly, since, now))
}

// unanswered reports whether no source answered the last search, by the job's resume record
// (WithUnanswered).
func unanswered(record string) bool {
	var r struct {
		Unanswered bool `json:"unanswered"`
	}
	return record != "" && json.Unmarshal([]byte(record), &r) == nil && r.Unanswered
}

// WithUnanswered is the record of a job whose search found nothing. nobody: no source
// answered it.
func WithUnanswered(record string, nobody bool) string {
	switch {
	case nobody:
		return withField(record, "unanswered", json.RawMessage(`true`))
	case unanswered(record):
		return withField(record, "unanswered", nil)
	}
	return record
}

// LooksAgain reports whether j waits for that look.
func (j Job) LooksAgain() bool {
	at := AgainAt(j.ResumeRelease)
	return j.Status == JobParked && !at.IsZero() && at.UnixMilli() == j.WaitUntil.UnixMilli()
}

// Unheard is what a job knows of its question that a list of titles asked and no source of its
// version has answered: when it is asked again, and in how many turns nobody answered that said
// no time (silentUntil). The resume record has it from the end of such a step to the end of the
// next one. In the turn of a list the list has the title searched for once more, in
// all its versions, unless one of them was heard: then each of the others goes on by itself
// (Walks.overTurn, putsOff).
type Unheard struct {
	At     time.Time
	Silent int
}

type unheardField struct {
	At     int64 `json:"at"`
	Silent int   `json:"silent"`
}

// Unheard is that of the job, zero for none.
func (j Job) Unheard() Unheard {
	var r struct {
		Unheard unheardField `json:"unheard"`
	}
	if j.ResumeRelease == "" || json.Unmarshal([]byte(j.ResumeRelease), &r) != nil {
		return Unheard{}
	}
	return Unheard{fromMS(r.Unheard.At), r.Unheard.Silent}
}

// WithUnheard is the record with that, or without it.
func WithUnheard(record string, u Unheard) string {
	if !u.At.IsZero() {
		b, _ := json.Marshal(unheardField{u.At.UnixMilli(), u.Silent})
		return withField(record, "unheard", b)
	} else if strings.Contains(record, `"unheard"`) {
		return withField(record, "unheard", nil)
	}
	return record
}

// AsksAgain is what the job, whose step at now asked and heard of no source what a records, keeps
// of its question: nothing once nobody is to be asked, or was silent as often as a list bears.
func (j Job) AsksAgain(a *core.SourceAnswers, now time.Time) Unheard {
	if unasked, held, _ := a.Unasked(); unasked && !held {
		return Unheard{}
	}
	had := j.Unheard().Silent
	until, silent, over := silentUntil(a, had, now)
	if over {
		return Unheard{}
	}
	return Unheard{turnAt(until, now), silent}
}

// asksOn reports whether j waits to ask that question by itself.
func (j Job) asksOn() bool {
	u := j.Unheard()
	return j.Status == JobParked && !u.At.IsZero() && u.At.UnixMilli() == j.WaitUntil.UnixMilli()
}

// OnlyWaits is record without what a search found, "" if it waits for nothing: it names the
// torrents that an account has and the job may still bind (match.Resume.Waits).
func OnlyWaits(record string) string {
	var r struct {
		Version int    `json:"v"`
		Waits   string `json:"waits"`
	}
	if record == "" || json.Unmarshal([]byte(record), &r) != nil || r.Waits == "" {
		return ""
	}
	r.Version = 1
	b, _ := json.Marshal(r)
	return string(b)
}

func withField(record, name string, value json.RawMessage) string {
	m := map[string]json.RawMessage{}
	if record != "" && json.Unmarshal([]byte(record), &m) != nil || m == nil {
		m = map[string]json.RawMessage{}
	}
	if m[name] = value; value == nil {
		if delete(m, name); len(m) == 0 {
			return ""
		}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

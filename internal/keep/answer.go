package keep

import (
	"context"
	"encoding/json"
	"strconv"
	"time"
)

// A person's Search for a film that is not out at home yet is one search. Once a
// source has answered it, the job's resume record has what it found under
// "answer", best first, and the job goes on with that instead of a search of its
// own. The matcher's own record beside it changes with every step.

// Answer is what the search a person asked for found; ok is false while no
// source has answered it.
func (j Job) Answer() (found []Pick, ok bool) {
	var r struct {
		Answer *[]Pick `json:"answer"`
	}
	if j.ResumeRelease == "" || json.Unmarshal([]byte(j.ResumeRelease), &r) != nil || r.Answer == nil {
		return nil, false
	}
	return *r.Answer, true
}

// NoteAnswer writes down, before anything is done with it, what the search j's
// person asked for found. The job's worker goes on with its revision.
func (s *Store) NoteAnswer(ctx context.Context, j Job, found []Pick) error {
	b, err := json.Marshal(append([]Pick{}, found...))
	if err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, `UPDATE keep_jobs SET resume_release=? WHERE id=? AND status='running' AND owner_node=?`, withAnswer(j.ResumeRelease, b), j.ID, j.OwnerNode))
}

// KeepAnswer is the resume record next with the answer that old has.
func KeepAnswer(old, next string) string {
	var r struct {
		Answer json.RawMessage `json:"answer"`
	}
	if old == next || old == "" || json.Unmarshal([]byte(old), &r) != nil || r.Answer == nil {
		return next
	}
	return withAnswer(next, r.Answer)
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
		return now, j.CreatedAt.Add(SeasonJobWait)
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

// A title that waits for a download place is searched for once a day. When a source last
// answered a search of its job is in the job's resume record under "searched": each version
// of a title has a job of its own, and what the history shows decides nothing.

// SearchedAt is that time, zero without one, and WithSearchedAt is the record with it.
func SearchedAt(record string) time.Time {
	var r struct {
		Searched int64 `json:"searched"`
	}
	if record == "" || json.Unmarshal([]byte(record), &r) != nil {
		return time.Time{}
	}
	return fromMS(r.Searched)
}

func WithSearchedAt(record string, at time.Time) string {
	if at.IsZero() || at.Equal(SearchedAt(record)) {
		return record
	}
	return withField(record, "searched", json.RawMessage(strconv.FormatInt(at.UnixMilli(), 10)))
}

func withAnswer(record string, answer json.RawMessage) string {
	return withField(record, "answer", answer)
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

package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A hand pick names one release of a candidate review by its token. The
// server takes the exact release from the stored choice; the picked job
// carries it, as a Pick, in its resume_release for its whole life, and the
// matcher takes that release or nothing.

var (
	// ErrChoiceStale refuses a pick whose token is unknown, revoked by an
	// earlier pick or clear, or belongs to a list that expired or no longer
	// matches the keep, its profile or the binding.
	ErrChoiceStale = errors.New("keep: the choice is no longer current")
	// ErrNoPick refuses a clear when the title has no pick to clear.
	ErrNoPick = errors.New("keep: the title has no pick")
	// ErrPicked refuses Search while a pick, active or failed, is the
	// title's latest job: only ClearPick returns it to automatic matching.
	ErrPicked = errors.New("keep: a release was picked for this title")
)

// Pick is a picked job's exact release: source, release ID, normalized
// info hash and file target (as a dispatch stores it), plus the safe name
// and size the pick summary shows. Its fields share their JSON names with
// the matcher's resume record, which carries them on. The stored target is
// the one every file selection for the pick uses. Private is not part of
// the identity: it is sticky, set when the review or any later sighting
// says the release is private, and every release Keep builds for the pick
// carries it.
type Pick struct {
	Version int    `json:"v"`
	Source  string `json:"source"`
	Release string `json:"release"`
	Content string `json:"content,omitempty"`
	Target  string `json:"target,omitempty"`
	Name    string `json:"name,omitempty"`
	Size    int64  `json:"size,omitempty"`
	Private bool   `json:"private,omitempty"`
}

// ParsePick decodes a resume record as a pick and reports whether its
// identity is complete and well formed.
func ParsePick(raw string) (Pick, bool) {
	var p Pick
	if raw == "" || json.Unmarshal([]byte(raw), &p) != nil {
		return Pick{}, false
	}
	return p, p.usable()
}

func (p Pick) usable() bool {
	_, ok := p.key()
	return ok
}

// key is the pick's target key; false when the identity is incomplete.
func (p Pick) key() (string, bool) {
	k, ok := TargetKey(p.Target)
	return k, ok && p.Version == 1 && p.Source != "" && p.Release != "" && validHash(p.Content)
}

// Same reports whether two picks name the same release: both usable, the
// same source, release ID and content, and the same file target key.
func (p Pick) Same(o Pick) bool {
	a, okA := p.key()
	b, okB := o.key()
	return okA && okB && p.Source == o.Source && p.Release == o.Release && p.Content == o.Content && a == b
}

// SamePick is Same on two encoded resume records.
func SamePick(old, next string) bool {
	var a, b Pick
	return old != "" && next != "" && json.Unmarshal([]byte(old), &a) == nil && json.Unmarshal([]byte(next), &b) == nil && a.Same(b)
}

// NextPick is the one rule for the record a picked job keeps after a pass:
// next when it names the same pick (SamePick), else old; private when old
// was, next is, or the pass saw the release private (seen). The flag is
// sticky.
func NextPick(old, next string, seen bool) string {
	rec := old
	if next != "" && SamePick(old, next) {
		rec = next
	}
	var o, n Pick
	if json.Unmarshal([]byte(rec), &n) != nil || n.Private || !seen && (json.Unmarshal([]byte(old), &o) != nil || !o.Private) {
		return rec
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(rec), &m) != nil {
		return rec
	}
	m["private"] = json.RawMessage("true")
	b, err := json.Marshal(m)
	if err != nil {
		return rec
	}
	return string(b)
}

// Encode is the resume record a new picked job starts with.
func (p Pick) Encode() string {
	b, _ := json.Marshal(p)
	return string(b)
}

// targetKey is what of a file target says which title or episode, or which
// named file, of a release is wanted. Every other field of
// core.ReleaseTarget only names, ranks or checks versions of that same
// title (TestTargetKeyFields classifies each one), and can change between
// two searches when the catalogue is refreshed.
type targetKey struct {
	Season, Episode                   int
	CanonicalSeason, CanonicalEpisode int
	AbsoluteEpisode                   int
	Cour, CourEpisode                 int
	SeasonSplit, Anime                bool
	EpisodeOrder                      core.EpisodeOrder
	Crosswalk                         bool // whether a crosswalk rule applies; its candidate list is catalogue data
	PackID, BroadcastDate             string
	FileIndex, MemberIndex            *int
	ExactFile, Member, FileName       string
	FileSelector                      *core.ReleaseFileSelector
	Track                             *core.TrackHint
	AllowNonVideo                     bool
	MIME                              string
	AddonSpecialEpisode               int
}

// TargetKeyOf is the one rule for comparing file targets: two targets with
// the same key want the same title or file of a release. A release without a
// target has the empty key.
func TargetKeyOf(t *core.ReleaseTarget) string {
	if t == nil {
		return ""
	}
	b, _ := json.Marshal(targetKey{
		Season: t.Season, Episode: t.Episode, CanonicalSeason: t.CanonicalSeason, CanonicalEpisode: t.CanonicalEpisode,
		AbsoluteEpisode: t.AbsoluteEpisode, Cour: t.Cour, CourEpisode: t.CourEpisode, SeasonSplit: t.SeasonSplit, Anime: t.Anime,
		EpisodeOrder: t.EpisodeOrder, Crosswalk: t.CrosswalkPack != nil, PackID: t.PackID, BroadcastDate: t.BroadcastDate,
		FileIndex: t.FileIndex, MemberIndex: t.MemberIndex, ExactFile: t.ExactFile, Member: t.Member, FileName: t.FileName,
		FileSelector: t.FileSelector, Track: t.Track, AllowNonVideo: t.AllowNonVideo, MIME: t.MIME,
		AddonSpecialEpisode: t.AddonSpecialEpisode,
	})
	return string(b)
}

// TargetKey is TargetKeyOf of a stored target ("" for none); false when
// the stored target does not decode.
func TargetKey(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	var t *core.ReleaseTarget
	if err := json.Unmarshal([]byte(raw), &t); err != nil || t == nil {
		return "", false
	}
	return TargetKeyOf(t), true
}

// Pick summary statuses.
const (
	PickQueued  = "queued"  // queued or running
	PickPending = "pending" // added, downloading on the account
	PickWaiting = "waiting" // any other wait (adds off, account full, unreadable)
	PickFailed  = "failed"  // ended: the release cannot be had
)

// PickSummary is the latest picked job of a binding as a card shows it.
// Outcome is the failure's cause (the picked release's last attempt
// outcome, or sends-spent) for a failed pick, else the job's outcome.
type PickSummary struct {
	Status     string
	Outcome    string
	Name       string
	Size       int64
	NameHidden bool // Name is HiddenName (ShownName)
}

// pickSummary is the one rule for a binding's pick summary, read from the
// latest job the card already reads: a picked job of the binding's current
// revision that is active or failed. Done and cancelled jobs show none.
func pickSummary(j *Job, revision int64) *PickSummary {
	if j == nil || j.Reason != ReasonPicked || j.BindingRevision != revision || !j.active() && j.Status != JobFailed {
		return nil
	}
	p, _ := ParsePick(j.ResumeRelease)
	out := &PickSummary{Size: p.Size, Outcome: string(j.Outcome)}
	if p.Name == "" {
		p.Name = HiddenName
	}
	out.Name, out.NameHidden = ShownName(p.Name)
	switch {
	case j.Status == JobQueued || j.Status == JobRunning:
		out.Status = PickQueued
	case j.Status == JobFailed:
		out.Status, out.Outcome = PickFailed, pickFailure(j, p.Release)
	case j.Outcome == JobDownloading:
		out.Status = PickPending
	default:
		out.Status = PickWaiting
	}
	return out
}

// pickFailures maps the attempt note that ended a pick to the summary's
// outcome. A job that failed with any other last note ran out of sends (its
// adds, the send cap or the spent-send rule).
var pickFailures = map[string]string{
	"refused": "refused", "failed": "failed", "not-arrived": "not-arrived", "no-account": "no-account", "gone": "gone",
	"unconfirmed-miss": "not-arrived", // a repeated clean miss, once it spends
}

// pickFailure is why the failed pick j of release ended: one of
// pickFailures' values or "sends-spent".
func pickFailure(j *Job, release string) string {
	if j.Adds >= MaxAdds && !Spent(j.Attempts, release) {
		return "sends-spent"
	}
	if out, ok := pickFailures[lastOutcome(j.Attempts, release)]; ok {
		return out
	}
	return "sends-spent"
}

// latestPick is the title's latest job when it is a pick of the current
// binding revision that is active or failed; ok false otherwise.
func (s *Store) latestPick(ctx context.Context, keepID int64, key core.RatingKey) (Job, bool, error) {
	revision, err := s.bindingRevision(ctx, keepID, key)
	if err != nil {
		return Job{}, false, err
	}
	jobs, err := s.jobs(ctx, latestJobsSQL(store.DialectOf(s.pool), oneBinding), keepID, key)
	if err != nil || len(jobs) == 0 {
		return Job{}, false, err
	}
	return jobs[0], pickSummary(&jobs[0], revision) != nil, nil
}

// Pick starts the job for the release token names in the title's ready
// candidate list. It refuses with ErrPinned under a strict pin, ErrBusy
// while a job is queued or running or an add is open, and ErrChoiceStale
// when the token is not current. A parked job is superseded, otherwise a
// job is added; every token of the list is revoked in the same
// transaction. The binding of a bound title moves only when the picked
// release is published.
func (s Service) Pick(ctx context.Context, p Principal, key core.RatingKey, token string) (string, error) {
	if !p.allows("sources.manage") {
		return "", ErrForbidden
	}
	if token == "" {
		return "", ErrChoiceStale
	}
	ctx, done, ok := s.enter(ctx)
	if !ok {
		return "", ErrClosing
	}
	defer done()
	var next Job
	err := s.pickTx(ctx, key, false, func(st *Store, tx *sql.Tx, k Keep, cur *Job) error {
		choice, row, err := st.choiceFor(ctx, k, key, token)
		if err != nil {
			return err
		}
		pick := Pick{Version: 1, Source: choice.Source, Release: choice.Release, Content: choice.Content, Target: choice.Target, Name: row.Name, Size: row.Size, Private: choice.Private}
		if !pick.usable() {
			return ErrChoiceStale
		}
		successor := Job{KeepID: k.ID, TitleKey: key, Kind: JobRetry, Batch: rand.Text(), Reason: ReasonPicked, ResumeRelease: pick.Encode()}
		if cur != nil {
			next, err = st.supersede(ctx, *cur, successor)
		} else {
			next, err = st.AddJob(ctx, successor)
		}
		if err != nil {
			return err
		}
		return st.revokeChoices(ctx, k.ID, key)
	})
	if err != nil {
		return "", err
	}
	s.Store.Changed(ctx)
	return next.Batch, nil
}

// ClearPick drops the title's pick, active or failed: a waiting picked job
// is cancelled, a failed one is closed as cancelled so its warning goes.
// An unbound title returns to automatic matching (a new job); a bound one
// keeps its binding and gets no job. Every token of the list is revoked.
func (s Service) ClearPick(ctx context.Context, p Principal, key core.RatingKey) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	ctx, done, ok := s.enter(ctx)
	if !ok {
		return ErrClosing
	}
	defer done()
	err := s.pickTx(ctx, key, true, func(st *Store, tx *sql.Tx, k Keep, cur *Job) error {
		j, picked, err := st.latestPick(ctx, k.ID, key)
		if err != nil {
			return err
		}
		if !picked {
			return ErrNoPick
		}
		var hold int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(hold_id,0) FROM keep_bindings WHERE keep_id=? AND title_key=?`, k.ID, key).Scan(&hold); err != nil {
			return err
		}
		switch {
		case hold == 0 && j.Status == JobParked:
			_, err = st.supersede(ctx, j, Job{KeepID: k.ID, TitleKey: key, Kind: JobRetry, Batch: rand.Text()})
		case hold == 0:
			// AddJob refreshes the warning and notifies.
			if err = st.dismissPick(ctx, j); err == nil {
				_, err = st.AddJob(ctx, Job{KeepID: k.ID, TitleKey: key, Kind: JobRetry, Batch: rand.Text()})
			}
		default:
			if err = st.dismissPick(ctx, j); err == nil {
				err = st.refreshNeeds(ctx, oneBinding, k.ID, key)
			}
			if err == nil {
				err = st.notify(ctx, tx)
			}
		}
		if err != nil {
			return err
		}
		return st.revokeChoices(ctx, k.ID, key)
	})
	if err != nil {
		return err
	}
	s.Store.Changed(ctx)
	return nil
}

// pickTx runs fn under the keep's lock after Act's checks: the title is
// kept, has no open add and no queued or running job; unless clearing, no
// strict pin chooses its release. fn gets the keep as locked and cur, the
// parked job, if any. Before keep/22 there is no candidate list:
// ErrPending.
func (s Service) pickTx(ctx context.Context, key core.RatingKey, clearing bool, fn func(*Store, *sql.Tx, Keep, *Job) error) error {
	return s.Store.tx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		if ok, err := st.applied(ctx, "keep", 22); err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
		k, err := st.Find(ctx, key, ScopeTitle, AutoSlot)
		if err != nil {
			return err
		}
		if k, err = lockKeep(ctx, tx, k.ID); err != nil {
			return err
		}
		// The pin is read now: a strict pin set after a review changes no
		// revision the list is judged by. Clearing a pick is always allowed.
		if pinned, err := st.strictPin(ctx, key); !clearing && (err != nil || pinned) {
			return errors.Join(err, pinnedErr(pinned))
		}
		if open, err := st.TitleDispatches(ctx, k.ID, key); err != nil || len(open) > 0 {
			return cmp.Or(err, ErrBusy)
		}
		var cur *Job
		switch j, err := activeJob(ctx, tx, k.ID, key); {
		case err == nil && j.Status != JobParked:
			return ErrBusy
		case err == nil:
			cur = &j
		case !errors.Is(err, ErrNotFound):
			return err
		}
		return fn(st, tx, k, cur)
	})
}

// choiceFor is the stored choice token names, with its display row, when
// the title's candidate list is ready (candidateState); ErrChoiceStale
// otherwise.
func (s *Store) choiceFor(ctx context.Context, k Keep, key core.RatingKey, token string) (Choice, Candidate, error) {
	var binding int64
	var stamp candidateStamp
	var rawRows, rawChoices sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT b.revision,c.keep_revision,c.binding_revision,c.profile,c.checked_at,c.candidates,c.choices
 FROM keep_bindings b LEFT JOIN keep_candidates c ON c.keep_id=b.keep_id AND c.title_key=b.title_key
 WHERE b.keep_id=? AND b.title_key=?`, k.ID, key).Scan(&binding, &stamp.keepRevision, &stamp.bindingRevision, &stamp.profile, &stamp.checked, &rawRows, &rawChoices)
	if errors.Is(err, sql.ErrNoRows) {
		return Choice{}, Candidate{}, ErrNotFound
	}
	if err != nil {
		return Choice{}, Candidate{}, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return Choice{}, Candidate{}, err
	}
	if candidateState(k, binding, stamp, now) != CandidatesReady {
		return Choice{}, Candidate{}, ErrChoiceStale
	}
	var rows candidateRows
	var choices []candidateChoice
	if json.Unmarshal([]byte(rawRows.String), &rows) != nil || json.Unmarshal([]byte(rawChoices.String), &choices) != nil {
		return Choice{}, Candidate{}, ErrChoiceStale
	}
	for _, c := range choices {
		if c.Token == token && c.Row >= 0 && c.Row < len(rows.Eligible) {
			return c.Choice, safeCandidate(rows.Eligible[c.Row].Candidate), nil
		}
	}
	return Choice{}, Candidate{}, ErrChoiceStale
}

// revokeChoices revokes every token of the title's list; its rows stay.
func (s *Store) revokeChoices(ctx context.Context, keepID int64, key core.RatingKey) error {
	_, err := s.db.ExecContext(ctx, `UPDATE keep_candidates SET choices='[]' WHERE keep_id=? AND title_key=? AND choices<>'[]'`, keepID, key)
	return err
}

// dismissPick cancels the picked job j, waiting or failed, at the revision
// read. The caller refreshes the binding's warning and notifies.
func (s *Store) dismissPick(ctx context.Context, j Job) error {
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled',park='',flag_at=NULL,wait_provider_id='',wait_account_fp='',selection_stop='',due_at=NULL,owner_node='',lease_until=0,revision=revision+1,updated_at=?
 WHERE id=? AND revision=? AND reason=? AND status IN ('waiting','failed')`, ms(at), j.ID, j.Revision, ReasonPicked))
}

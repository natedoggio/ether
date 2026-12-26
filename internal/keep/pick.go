package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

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
	// ErrOlderServer refuses what an older server beside this one would undo.
	ErrOlderServer = errors.New("keep: an older server of the household does not know this")
	// ErrSourceGone, ErrSourceOff and ErrSourceDay say why nothing is looked for at an
	// indexer: it is not there any more, it is switched off, or its daily limit leaves
	// nothing for that on any day.
	ErrSourceGone = errors.New("keep: there is no such indexer")
	ErrSourceOff  = errors.New("keep: the indexer is switched off")
	ErrSourceDay  = errors.New("keep: the daily limit of the indexer leaves nothing for this")
	// ErrNoPick refuses a clear when the title has no pick to clear.
	ErrNoPick = errors.New("keep: the title has no pick")
	// ErrPicked refuses Search while a pick, active or failed, is the
	// title's latest job: only ClearPick returns it to automatic matching.
	ErrPicked = errors.New("keep: a release was picked for this title")
)

// Pick is a picked job's exact release: source, release ID, normalized
// info hash (none for an NZB) and file target (as a dispatch stores it), plus the safe name
// and size the pick summary shows. Its fields share their JSON names with
// the matcher's resume record, which carries them on. The stored target is
// the one every file selection for the pick uses. Private is not part of
// the identity: it is sticky, set when the review or any later sighting
// says the release is private, and every release Keep builds for the pick
// carries it. Season is not part of it either: it says that a season's list
// named the release, so the pick is looked for by a season search again. A
// search for the one episode may never list it.
type Pick struct {
	Version  int    `json:"v"`
	Protocol string `json:"protocol,omitempty"` // UsenetProtocol for an NZB, empty for a torrent
	Source   string `json:"source"`
	Release  string `json:"release"`
	Content  string `json:"content,omitempty"`
	Target   string `json:"target,omitempty"`
	Name     string `json:"name,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Private  bool   `json:"private,omitempty"`
	Episode  string `json:"episode,omitempty"` // the release was offered for (Story.id)
	Season   bool   `json:"season,omitempty"`
	// Language, Audio and Posted are what the source says of a release beside its
	// name, for a job that ranks it without its source: a season's, and one that is
	// offered it (Job.Fed). Language is that of the source's releases
	// (core.Release.SourceLanguage). Audio has the languages of this one that its name
	// does not have, with commas between them, and Posted is when it was posted, in
	// milliseconds.
	Language string `json:"language,omitempty"`
	Audio    string `json:"audio,omitempty"`
	Posted   int64  `json:"posted,omitempty"`
	// Published is when its source says it listed the release, if it says that beside when it
	// was posted: one of the two can be a time to come.
	Published int64 `json:"published,omitempty"`
	// Listed is the first time at which an NZB is known to have been there, in milliseconds:
	// when a feed listed it first, or the earliest that any of its listings says (foundRows). No
	// rule about a film's dates may go by it.
	Listed int64 `json:"listed,omitempty"`
	// GUID and Link are how an NZB is asked for that an earlier search found: Link
	// is at the indexer's own address, without what gives access to it. A pick is
	// looked for again and has neither.
	GUID string `json:"guid,omitempty"`
	Link string `json:"link,omitempty"`
	// Saved is the vault's key of an NZB that is in the store, which needs neither.
	Saved string `json:"saved,omitempty"`
	// By, FileSize and Account are of a release that is put back (Job.Repairs):
	// what had made it the title's choice, which it is again, the size of its
	// file, and the account that lost it.
	By       BoundBy `json:"by,omitempty"`
	FileSize int64   `json:"file_size,omitempty"`
	Account  string  `json:"account,omitempty"`
	// Sent: a season's job has begun its one add (Job.Sent).
	Sent bool `json:"sent,omitempty"`
	// No is which accounts said no to the torrent in earlier jobs of the season, and
	// until when they are not asked again.
	No []AccountNo `json:"no,omitempty"`
	// More are the other NZBs that a season's job has for its episode, best first
	// (Job.NZBs). They have no More of their own.
	More []Pick `json:"more,omitempty"`
	// Unproven: the season knows that no check can prove this NZB whole for the episode,
	// and has nothing else for it.
	Unproven bool `json:"unproven,omitempty"`
	// End and EndUntil (milliseconds) are how a season's job ended
	// (Job.SeasonEnd).
	End      SeasonEnd `json:"end,omitempty"`
	EndUntil int64     `json:"end_until,omitempty"`
}

// AccountNo is that an account said no to an add, and what (Settlement.No). Until (in
// milliseconds) is when it may be asked again.
type AccountNo struct {
	Account string `json:"by"`
	No      string `json:"no"`
	Until   int64  `json:"until,omitempty"`
}

// Ends is Until.
func (n AccountNo) Ends() time.Time { return fromMS(n.Until) }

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
	content := p.Protocol == "" && validHash(p.Content) || p.Protocol == UsenetProtocol && p.Content == ""
	return k, ok && p.Version == 1 && p.Source != "" && p.Release != "" && content
}

// release is what a season's list or a feed names, as its blocks may name it.
func (p Pick) release() core.Release {
	r := core.Release{ID: p.Release, Name: p.Name, InfoHash: p.Content, Protocol: core.ProtocolTorrent, Size: p.Size}
	if p.Protocol == UsenetProtocol {
		r.Protocol, r.IndexerID, r.GUID, r.NZBURL, r.ContentID = core.ProtocolUsenet, p.Source, p.GUID, p.Link, p.Saved
	}
	if p.Target != "" && json.Unmarshal([]byte(p.Target), &r.Target) != nil {
		r.Target = nil
	}
	return r
}

// offerKey names what a season's lead gets, for every episode that it can be for: a torrent
// by its hash, an NZB by what its indexer calls it (core.NZBOffer).
func (p Pick) offerKey() string {
	if p.Protocol != UsenetProtocol {
		return p.Content
	}
	id := p.GUID
	if id == "" {
		var t core.ReleaseTarget
		_ = json.Unmarshal([]byte(p.Target), &t)
		id = cmp.Or(t.PackID, p.Release)
	}
	return core.NZBOffer(p.Source, id)
}

const nzbKey = core.NZBOfferPrefix

// isNZB reports whether an offerKey is that of an NZB.
func isNZB(key string) bool { return strings.HasPrefix(key, nzbKey) }

// Same reports whether two picks name the same release: both usable, the
// same protocol, source, release ID and content, and the same file target key.
func (p Pick) Same(o Pick) bool {
	a, okA := p.key()
	b, okB := o.key()
	return okA && okB && p.Protocol == o.Protocol && p.Source == o.Source && p.Release == o.Release && p.Content == o.Content && a == b
}

// SamePick is Same on two encoded resume records.
func SamePick(old, next string) bool {
	var a, b Pick
	return old != "" && next != "" && json.Unmarshal([]byte(old), &a) == nil && json.Unmarshal([]byte(next), &b) == nil && a.Same(b)
}

// NextPick is the one rule for the record a picked job keeps after a pass:
// next when it names the same pick (SamePick), else old; private when old
// was, next is, or the pass saw the release private (seen), from a season's
// list when either is, and sent when old was. These flags are sticky, and so are No,
// More, and how an NZB is asked for.
func NextPick(old, next string, seen bool) string {
	rec := old
	if next != "" && SamePick(old, next) {
		rec = next
	}
	var o, n Pick
	if json.Unmarshal([]byte(rec), &n) != nil {
		return rec
	}
	_ = json.Unmarshal([]byte(old), &o)
	private, season, sent := !n.Private && (seen || o.Private), !n.Season && o.Season, !n.Sent && o.Sent
	no, more, how := len(n.No) == 0 && len(o.No) > 0, len(n.More) == 0 && len(o.More) > 0, n.GUID+n.Link == "" && o.GUID+o.Link != ""
	if !private && !season && !sent && !no && !more && !how {
		return rec
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(rec), &m) != nil {
		return rec
	}
	if private {
		m["private"] = json.RawMessage("true")
	}
	if sent {
		m["sent"] = json.RawMessage("true")
	}
	if season {
		m["season"] = json.RawMessage("true")
	}
	if no {
		m["no"], _ = json.Marshal(o.No)
	}
	if more {
		m["more"], _ = json.Marshal(o.More)
	}
	if how {
		m["guid"], _ = json.Marshal(o.GUID)
		m["link"], _ = json.Marshal(o.Link)
	}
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
	NameHidden bool   // Name is HiddenName (ShownName)
	Protocol   string // UsenetProtocol for an NZB, empty for a torrent
	// SelectionStop is why the file selection of a failed pick's add
	// stopped; empty for any other end.
	SelectionStop string
}

// pickSummary is the one rule for a binding's pick summary, read from the
// latest job the card already reads: a picked job of the binding's current
// revision that is active or failed. Done and cancelled jobs show none.
func pickSummary(j *Job, revision int64) *PickSummary {
	if j == nil || j.Reason != ReasonPicked || j.BindingRevision != revision || !j.active() && j.Status != JobFailed {
		return nil
	}
	p, _ := ParsePick(j.ResumeRelease)
	out := &PickSummary{Protocol: p.Protocol, Size: p.Size, Outcome: string(j.Outcome)}
	if p.Name == "" {
		p.Name = HiddenName
	}
	out.Name, out.NameHidden = ShownName(p.Name)
	switch {
	case j.Status == JobQueued || j.Status == JobRunning:
		out.Status = PickQueued
	case j.Status == JobFailed:
		out.Status, out.Outcome = PickFailed, pickFailure(j, p)
		out.SelectionStop = j.SelectionStop
	case j.Outcome == JobDownloading:
		out.Status = PickPending
	default:
		out.Status = PickWaiting
	}
	return out
}

// endedPick is the release that a person picked for a title, if the latest job of the title,
// j, is that pick and ended because the title was marked (settleWork).
func endedPick(j *Job) *PickSummary {
	if j == nil || j.Reason != ReasonPicked || j.Status != JobCancelled || j.Outcome != needRenumbered {
		return nil
	}
	p, _ := ParsePick(j.ResumeRelease)
	out := &PickSummary{Protocol: p.Protocol, Size: p.Size}
	out.Name, out.NameHidden = ShownName(cmp.Or(p.Name, HiddenName))
	return out
}

// pickFailures maps the attempt note that ended a pick to the summary's
// outcome (pickFailure). A job that failed with any other note ran out of
// sends (its adds, the send cap or the spent-send rule).
var pickFailures = map[string]string{
	"refused": "refused", "failed": "failed", "not-arrived": "not-arrived", "no-account": "no-account", attemptGone: attemptGone,
	// Repeated misses, once they spend.
	unconfirmedMiss: "not-arrived", unselectedMiss: attemptFailed,
	attemptStalled: attemptStalled,
	NZBRefused:     NZBRefused, NZBIncomplete: NZBIncomplete, NZBWrongFile: NZBWrongFile, NZBNotMedia: NZBNotMedia, NZBUnclear: NZBUnclear,
}

// pickFailure is why the failed pick p of job j ended: one of pickFailures'
// values or "sends-spent". The last note that says something of the pick
// decides: what a search saw afterwards, or how long the release was passed
// over, does not. A single miss that has not spent it (Spent) says so only as
// the very last one.
func pickFailure(j *Job, p Pick) string {
	spent := Spent(j.Attempts, p.Release, p.Content)
	if !j.TriesLeft(0) && !spent {
		return "sends-spent"
	}
	last := true
	for _, a := range slices.Backward(j.Attempts) {
		if !a.about(p.Release, p.Content) {
			continue
		}
		miss := a.Outcome == unconfirmedMiss || a.Outcome == unselectedMiss
		if out, ok := pickFailures[a.Outcome]; ok && (!miss || spent || last) {
			return out
		}
		if !a.seen() && a.Outcome != attemptHeld {
			break
		}
		last = false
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
	jobs, err := s.jobs(ctx, latestJobsSQL(store.DialectOf(s.pool), jobColumns, oneBinding), keepID, key)
	if err != nil || len(jobs) == 0 {
		return Job{}, false, err
	}
	return jobs[0], pickSummary(&jobs[0], revision) != nil, nil
}

// Pick starts the job for the release token names in the title's ready
// candidate list. It refuses with ErrPinned under a strict pin, ErrBusy
// while a job (but a season's) is queued or running or an add is open, and
// ErrChoiceStale when the token is not current, and with ErrOlderServer for an NZB
// while one of the household's servers would not know it. The title's job is superseded,
// or else one is added; every token of the list is revoked in the same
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
	at, _, err := s.episodeAt(ctx, key)
	if err != nil {
		return "", err
	}
	now := at.Story
	nzbs := true
	if s.NZBsKnown != nil {
		if nzbs, err = s.NZBsKnown(ctx); err != nil {
			return "", err
		}
	}
	var next Job
	err = s.pickTx(ctx, key, false, func(st *Store, tx *sql.Tx, k Keep, versions []Keep, cur *Job) error {
		givenUp := false
		if len(versions) > 0 {
			var err error
			if givenUp, err = st.givenUp(ctx, tx, versions, now); err != nil {
				return err
			}
		}
		choice, row, episode, err := st.choiceFor(ctx, k, key, token)
		if err != nil {
			return err
		}
		if EpisodeOf(episode).Other(now) {
			return ErrChoiceStale
		}
		pick := Pick{Version: 1, Protocol: choice.Protocol, Source: choice.Source, Release: choice.Release, Content: choice.Content, Target: choice.Target, Name: row.Name, Size: row.Size, Private: choice.Private, Episode: episode, Season: choice.Season}
		if !pick.usable() {
			return ErrChoiceStale
		}
		if pick.Protocol == UsenetProtocol && !nzbs {
			return ErrOlderServer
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
		if err := st.revokeChoices(ctx, k.ID, key); err != nil {
			return err
		}
		if givenUp {
			if err := s.searchBeside(ctx, tx, st, versions, k.ID, now, next.Batch); err != nil {
				return err
			}
		}
		if err := st.searchAnew(ctx, k.ID, key, now, p.ID); err != nil {
			return err
		}
		return st.recordNow(ctx, HistoryEvent{Title: key, Keep: k.ID, Event: EventPicked, Name: row.Name, Size: row.Size, Actor: p.ID})
	})
	if err != nil {
		return "", s.refused(key, err)
	}
	s.Store.Changed(ctx)
	return next.Batch, nil
}

// searchBeside begins a Search for the versions beside row picked that have no copy, when a
// pick gives the title up in all of them: the mark ended their work, and it goes (searchAnew).
// As in searchFound, what only a show keeps is its season's to look for. One that cannot be
// searched for keeps nobody from the pick.
func (s Service) searchBeside(ctx context.Context, tx *sql.Tx, st *Store, versions []Keep, picked int64, now Story, batch string) error {
	for _, r := range versions {
		if r.ID == picked {
			continue
		}
		is, err := st.standing(ctx, r.ID)
		if err != nil {
			return err
		}
		none, err := st.HasNoCopy(ctx, r.ID, r.TitleKey)
		if err != nil {
			return err
		}
		if !none || !is.own || s.profileGone(r) != nil {
			continue
		}
		if _, err := st.act(ctx, tx, r, ActionSearch, searchAsk{now: now}, false, batch); err != nil && !refusesOne(err) {
			return err
		}
	}
	return nil
}

// ClearPick drops the title's pick, active or failed: a waiting picked job
// is cancelled, a failed one is closed as cancelled so its warning goes.
// An unbound title returns to automatic matching (a new job); a bound one
// keeps its binding and gets no job, and neither does one a show alone keeps
// and does not want. Every token of the list is revoked.
func (s Service) ClearPick(ctx context.Context, p Principal, key core.RatingKey) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	ctx, done, ok := s.enter(ctx)
	if !ok {
		return ErrClosing
	}
	defer done()
	err := s.pickTx(ctx, key, true, func(st *Store, tx *sql.Tx, k Keep, _ []Keep, cur *Job) error {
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
		wanted, err := st.wanted(ctx, k.ID)
		if err != nil {
			return err
		}
		// Its loss is locked before the season's rows (locks.go).
		if err := st.lookAgain(ctx, k.ID); err != nil {
			return err
		}
		switch {
		case !wanted: // nothing is started for it
			if err = st.dismissPick(ctx, j); err == nil {
				err = st.refreshNeeds(ctx, oneBinding, k.ID, key)
			}
			if err == nil {
				err = st.notify(ctx, tx)
			}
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
		if err := st.revokeChoices(ctx, k.ID, key); err != nil {
			return err
		}
		pick, _ := ParsePick(j.ResumeRelease)
		return st.recordNow(ctx, HistoryEvent{Title: key, Keep: k.ID, Event: EventPickCleared, Name: pick.Name, Size: pick.Size, Actor: p.ID})
	})
	if err != nil {
		return err
	}
	s.Store.Changed(ctx)
	return nil
}

// pickTx runs fn under the keep's lock after Act's checks: the title is
// kept, has no open add and no queued or running job but a season's, which a
// pick replaces; unless clearing, no strict pin chooses its release. fn gets the
// first row that is pressed (pressedRows) as locked or, to clear, the first of these with a
// pick; the rows of all versions if there are several; and cur, the job to replace, if any.
// Before keep/22 there is no candidate list: ErrPending.
func (s Service) pickTx(ctx context.Context, key core.RatingKey, clearing bool, fn func(*Store, *sql.Tx, Keep, []Keep, *Job) error) error {
	return s.Store.personTx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		if ok, err := st.applied(ctx, "keep", 22); err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
		k, err := st.lockTitle(ctx, key, ScopeTitle)
		if err != nil {
			return err
		}
		var versions []Keep
		stand := []Keep{k}
		if k.Several {
			if versions, err = st.lockVersionRows(ctx, k.ID); err != nil {
				return err
			}
			stand = versions
		}
		pressed, err := ofVersion(stand, s.version)
		if err != nil {
			return err
		}
		k = pressed[0] // whose list it is (pressedRows)
		for i := 0; clearing && len(pressed) > 1 && i < len(pressed); i++ {
			if _, picked, err := st.latestPick(ctx, pressed[i].ID, key); err != nil {
				return err
			} else if picked {
				k = pressed[i]
				break
			}
		}
		if !clearing {
			if err := st.eligible(ctx, k.ID); err != nil {
				return err
			}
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
		switch j, err := st.activeJob(ctx, tx, k.ID, key); {
		case err == nil && j.Status != JobParked && (clearing || !j.yields()):
			return ErrBusy
		case err == nil:
			cur = &j
		case !errors.Is(err, ErrNotFound):
			return err
		}
		return fn(st, tx, k, versions, cur)
	})
}

// choiceFor is the stored choice token names, with its display row and the
// episode the list was made for: of the title's own candidate list or of its
// season's, when that list is ready (candidateState). ErrChoiceStale otherwise,
// and for a list that cannot be read.
func (s *Store) choiceFor(ctx context.Context, k Keep, key core.RatingKey, token string) (Choice, Candidate, string, error) {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return Choice{}, Candidate{}, "", err
	}
	for _, read := range []func(context.Context, Keep, core.RatingKey) (storedList, error){s.titleList, s.seasonList} {
		l, err := read(ctx, k, key)
		if errors.Is(err, errListUnreadable) {
			continue
		}
		if err != nil {
			return Choice{}, Candidate{}, "", err
		}
		if choice, row, err := l.choice(token, now); err == nil {
			return choice, row, l.rows.Episode, nil
		}
	}
	return Choice{}, Candidate{}, "", ErrChoiceStale
}

// revokeChoices revokes every token of the title, in its own list and in its
// season's; the rows stay.
func (s *Store) revokeChoices(ctx context.Context, keepID int64, key core.RatingKey) error {
	if ok, err := s.applied(ctx, "keep", seasonStep); err != nil {
		return err
	} else if ok { // before the title's own list (locks.go)
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET choices='[]' WHERE keep_id=? AND title_key=? AND choices<>'[]'`, keepID, key); err != nil {
			return err
		}
	}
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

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
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A candidate review is one explicit Keep search for a kept film or
// episode, run only when a manager asks for it. Its list is stored per
// binding until the next review replaces it, even with an empty list, and
// goes with the keep. Each stored list names the keep revision, binding
// revision and profile it was searched under: once any of them changes, or
// after candidateWindow by the database clock, it is still shown but no
// longer offers a choice.

var (
	// ErrPinned refuses a review while a strict pin chooses the release.
	ErrPinned = errors.New("keep: a strict pin chooses the release")
	// ErrNotReleased refuses a review of a title that is not out yet; the
	// matcher does not search for it either.
	ErrNotReleased = errors.New("keep: the title is not out yet")
	// ErrChanged refuses to store a review whose keep, profile or binding
	// changed while it searched.
	ErrChanged = errors.New("keep: the title changed during the search")
	// ErrSearchFailed is a review whose search gave no answer at all.
	ErrSearchFailed = errors.New("keep: the search did not complete")
	// ErrClosing refuses a review once the server has begun to shut down.
	ErrClosing = errors.New("keep: the server is shutting down")
)

const (
	candidateWindow = 6 * time.Hour
	// reviewDeadline covers the search (its own 30 s), the account reading
	// and the save: one absolute deadline for the whole review. reviewSave of
	// it is the save's: an account that has not answered by then is not read.
	reviewDeadline    = 45 * time.Second
	reviewSave        = 10 * time.Second
	maxEligible       = 128
	maxRuledOut       = 64
	maxCandidateBytes = 256 << 10
	maxLanguages      = 8
)

// Held states of a candidate from the review's one account reading; of an NZB
// from the vault, where it is stored or not.
const (
	HeldYes     = "held"    // finished on an account, or stored
	HeldPending = "pending" // on an account, not finished (transfer or file selection)
	HeldNone    = "none"    // every active account proved absence and none has it
	HeldUnknown = "unknown" // an account could not prove absence, or no hash
)

// Candidate states.
const (
	CandidatesNone    = "none"    // never reviewed
	CandidatesReady   = "ready"   // rows carry tokens
	CandidatesExpired = "expired" // older than candidateWindow
	CandidatesStale   = "stale"   // keep revision, binding revision or profile changed
)

// Quality is what the release name says about the copy.
type Quality struct {
	Height      int      `json:"height,omitempty"`
	Source      string   `json:"source,omitempty"`
	VideoCodec  string   `json:"videoCodec,omitempty"`
	HDR10       bool     `json:"hdr10,omitempty"`
	DolbyVision bool     `json:"dolbyVision,omitempty"`
	AudioCodec  string   `json:"audioCodec,omitempty"`
	Atmos       bool     `json:"atmos,omitempty"`
	Channels    string   `json:"channels,omitempty"`
	Edition     string   `json:"edition,omitempty"`
	Group       string   `json:"group,omitempty"`
	Languages   []string `json:"languages,omitempty"`
}

// Candidate is one listed release as a response carries it: display fields
// only, every text through SafeName. Token is set only on an eligible row
// of a ready list.
type Candidate struct {
	Token       string          `json:"token,omitempty"`
	Rank        int             `json:"rank"`
	Protocol    string          `json:"protocol,omitempty"` // UsenetProtocol for an NZB, empty for a torrent
	Name        string          `json:"name"`
	NameHidden  bool            `json:"nameHidden,omitempty"` // Name is HiddenName (ShownName)
	Source      string          `json:"source,omitempty"`
	Origin      string          `json:"origin,omitempty"`
	Size        int64           `json:"size,omitempty"`
	PublishedAt time.Time       `json:"publishedAt,omitzero"`
	Quality     Quality         `json:"quality"`
	Held        string          `json:"held"`
	Current     bool            `json:"current,omitempty"`
	Reason      core.KeepReason `json:"reason,omitempty"`
	Pack        *Pack           `json:"pack,omitempty"` // only in a season's list (seasons.go)
}

// Candidates is a title's stored review.
type Candidates struct {
	State          string      `json:"state"`
	SearchedAt     time.Time   `json:"searchedAt,omitzero"`
	PickableUntil  time.Time   `json:"pickableUntil,omitzero"`
	Profile        string      `json:"profile,omitempty"`
	Pinned         bool        `json:"pinned"`
	Partial        bool        `json:"partial"`
	Coverage       string      `json:"coverage,omitempty"`
	HeldIncomplete bool        `json:"heldIncomplete"`
	NonTorrents    int         `json:"nonTorrents"`
	Omitted        int         `json:"omitted"`
	Eligible       []Candidate `json:"eligible"`
	RuledOut       []Candidate `json:"ruledOut"`
}

// Choice is the exact release an eligible row names, as the matcher finds
// it again: its source, release ID, normalized info hash and file target
// (encoded as a dispatch stores it). It never leaves the server.
type Choice struct {
	Version  int    `json:"v"`
	Protocol string `json:"protocol,omitempty"` // as Candidate.Protocol
	Source   string `json:"source"`
	Release  string `json:"release"`
	Content  string `json:"content"`
	Target   string `json:"target,omitempty"`
	// Private is the search's private flag for the release; a pick keeps
	// it (keep.Pick.Private).
	Private bool `json:"private,omitempty"`
	// Season says that a season's list named the release (Pick.Season). It
	// follows from where the choice is stored.
	Season bool `json:"-"`
}

// storedCandidate adds what Current is computed from.
type storedCandidate struct {
	Candidate
	Release string `json:"release,omitempty"`
	Content string `json:"content,omitempty"`
}

// candidateRows is the candidates column: the list and how it was searched.
type candidateRows struct {
	Coverage       string            `json:"coverage,omitempty"`
	Partial        bool              `json:"partial,omitempty"`
	HeldIncomplete bool              `json:"heldIncomplete,omitempty"`
	Episode        string            `json:"episode,omitempty"` // it was made for (Story.id)
	NonTorrents    int               `json:"nonTorrents,omitempty"`
	Omitted        int               `json:"omitted,omitempty"`
	Eligible       []storedCandidate `json:"eligible"`
	RuledOut       []storedCandidate `json:"ruledOut"`
}

// candidateChoice is one entry of the choices column: a token and the
// eligible row it chooses. Clearing this column revokes every token and
// keeps the rows.
type candidateChoice struct {
	Token  string `json:"token"`
	Row    int    `json:"row"`
	Choice Choice `json:"choice"`
}

func (c candidateChoice) row() int { return c.Row }

// holdings is one reading of every active account (Service.HeldOn): the
// accounts that have each listed info hash. complete says that a hash missing
// from it is proven to be on no account. saved is which of a review's NZBs are
// stored (savedNZBs).
type holdings struct {
	on       map[string][]Place
	complete bool
	saved    map[string]bool
}

// reviews joins concurrent reviews of one title on this node.
type reviews struct {
	mu      sync.Mutex
	running map[string]*review
	// joinHook, set only by tests, runs as each caller joins a run.
	joinHook func()
}

type review struct {
	done chan struct{}
	err  error
}

// Candidates reads the title's stored review. It searches nothing and asks
// no provider.
func (s Service) Candidates(ctx context.Context, p Principal, key core.RatingKey) (Candidates, error) {
	if !p.allows("sources.manage") {
		return Candidates{}, ErrForbidden
	}
	var out Candidates
	err := s.Store.snapshot(ctx, func(st *Store) error {
		var err error
		out, err = st.candidates(ctx, key, s.version)
		return err
	})
	return out, err
}

// SearchCandidates runs one review and stores it: one Keep search and one
// reading of the accounts, in parallel, under one deadline. Concurrent
// reviews of the title on this node share one run. A complete search is
// stored, even empty; an incomplete one is stored as partial when it found
// indexer rows and stores nothing when it found none (KeepReview.Verdict).
func (s Service) SearchCandidates(ctx context.Context, p Principal, key core.RatingKey) (Candidates, error) {
	if !p.allows("sources.manage") {
		return Candidates{}, ErrForbidden
	}
	if s.Review == nil || s.CatalogTitle == nil {
		return Candidates{}, ErrSearchFailed
	}
	var k Keep
	var revision int64
	err := s.Store.snapshot(ctx, func(st *Store) error {
		if ok, err := st.applied(ctx, "keep", 22); err != nil || !ok {
			return cmp.Or(err, ErrPending)
		}
		rows, err := st.pressedRows(ctx, key, s.version)
		if err != nil {
			return err
		}
		k = rows[0]
		if err = cmp.Or(s.profileGone(k), st.eligible(ctx, k.ID)); err != nil {
			return err
		}
		if revision, err = st.bindingRevision(ctx, k.ID, key); err != nil {
			return err
		}
		if pinned, err := st.strictPin(ctx, key); err != nil || pinned {
			return errors.Join(err, pinnedErr(pinned))
		}
		return nil
	})
	if err != nil {
		return Candidates{}, err
	}
	if err := s.Store.reviews.join(ctx, strconv.FormatInt(k.ID, 10)+":"+key.String(), func() error {
		work, done, ok := s.enter(context.Background())
		if !ok {
			return ErrClosing
		}
		defer done()
		return s.review(work, k, revision, key)
	}); err != nil {
		return Candidates{}, err
	}
	return s.Candidates(ctx, p, key)
}

// enter admits work under parent to the server's lifetime work
// (Service.Work), so shutdown cancels it and waits for it. Without Work it
// runs on parent.
func (s Service) enter(parent context.Context) (context.Context, func(), bool) {
	if s.Work == nil {
		return parent, func() {}, true
	}
	return s.Work(parent)
}

// guarded runs fn; a panic becomes a failed search. The review runs outside
// the request's goroutine, where net/http would have recovered it.
func guarded(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: panic: %v", ErrSearchFailed, r)
		}
	}()
	return fn()
}

func pinnedErr(pinned bool) error {
	if pinned {
		return ErrPinned
	}
	return nil
}

// join runs fn once for name while callers wait, each until its own context
// ends. fn runs detached from the first caller, so one closed request does
// not end the others' review.
func (r *reviews) join(ctx context.Context, name string, fn func() error) error {
	r.mu.Lock()
	run, ok := r.running[name]
	if !ok {
		if r.running == nil {
			r.running = map[string]*review{}
		}
		run = &review{done: make(chan struct{})}
		r.running[name] = run
		go func() {
			defer func() {
				r.mu.Lock()
				delete(r.running, name)
				r.mu.Unlock()
				close(run.done)
			}()
			run.err = guarded(fn)
		}()
	}
	hook := r.joinHook
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	select {
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// review searches, reads the accounts and stores the list if the keep, its
// profile, the binding and the pin are as they were before the search. work
// is the server-lifetime context; one deadline covers all of it.
func (s Service) review(work context.Context, k Keep, revision int64, key core.RatingKey) error {
	ctx, stop := context.WithTimeout(work, reviewDeadline)
	defer stop()
	t, err := s.catalogued(ctx, key)
	if err != nil {
		return err
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	episode := StoryOf(t)
	if _, _, err := s.Store.asks(ctx, k.ID, episode); err != nil {
		return s.refused(key, err)
	}
	if t.IsFutureRelease(now) {
		return ErrNotReleased
	}
	var found core.KeepReview
	held, coverage, err := s.searchAndRead(ctx, func(ctx context.Context) (err error) {
		found, err = s.Review(ctx, t, k.Asker())
		return err
	})
	partial, err := reviewOutcome(found, err)
	if err != nil {
		return err
	}
	rctx, done := beforeSave(ctx)
	defer done()
	held.saved = s.savedNZBs(rctx, reviewRows(found))
	rows, choices := candidateList(found, held)
	rows.Episode = episode.id()
	rows.Partial, rows.Coverage = partial, coverage
	rawRows, rawChoices, err := fitCandidates(&rows, choices)
	if err != nil {
		return err
	}
	save := ctx
	return s.Store.tx(save, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		cur, err := lockKeep(save, tx, k.ID)
		if errors.Is(err, ErrNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cur.Revision != k.Revision || cur.Profile != k.Profile {
			return ErrChanged
		}
		if r, err := st.bindingRevision(save, k.ID, key); err != nil || r != revision {
			return errors.Join(err, changedErr(err == nil))
		}
		if pinned, err := st.strictPin(save, key); err != nil || pinned {
			return errors.Join(err, pinnedErr(pinned))
		}
		at, err := st.DatabaseTime(save)
		if err != nil {
			return err
		}
		// Recording a review changes no revision and wakes no runner.
		_, err = tx.ExecContext(save, `INSERT INTO keep_candidates(keep_id,title_key,keep_revision,binding_revision,profile,checked_at,candidates,choices) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(keep_id,title_key) DO UPDATE SET keep_revision=excluded.keep_revision,binding_revision=excluded.binding_revision,profile=excluded.profile,checked_at=excluded.checked_at,candidates=excluded.candidates,choices=excluded.choices`,
			k.ID, key, k.Revision, revision, k.Profile, ms(at), string(rawRows), string(rawChoices))
		return err
	})
}

// beforeSave ends reviewSave before ctx does.
func beforeSave(ctx context.Context) (context.Context, context.CancelFunc) {
	end, _ := ctx.Deadline()
	return context.WithDeadline(ctx, end.Add(-reviewSave))
}

// searchAndRead runs search and beside it one reading of the accounts. Both
// have until reviewSave before ctx's deadline: what was found by then is still
// stored. The reading is joined however the search ends, a panic included, so
// it never runs on after the call, and it has no longer than beside a person's search.
// coverage names the kinds of the sources
// that refused Keep.
func (s Service) searchAndRead(ctx context.Context, search func(context.Context) error) (held holdings, coverage string, err error) {
	ctx, stop := beforeSave(ctx)
	defer stop()
	var wg sync.WaitGroup
	if s.HeldOn != nil {
		wg.Go(func() {
			_ = guarded(func() error {
				reading, enough := context.WithTimeout(ctx, seasonDeadline-reviewSave)
				defer enough()
				held.on, held.complete = s.HeldOn(reading)
				return nil
			})
		})
	}
	sctx, missed := core.WithSearchCoverage(ctx)
	err = guarded(func() error { return search(sctx) })
	wg.Wait()
	return held, strings.Join(missed.KeepCoverage(), ","), err
}

// catalogued is the kept title key. The keep exists: a catalogue miss is a
// failed search, never a missing keep, so the cause is kept out of the error
// chain.
func (s Service) catalogued(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	t, err := s.CatalogTitle(ctx, key)
	if err == nil && (t == nil || t.Key != key) {
		err = errors.New("not catalogued")
	}
	if err != nil {
		return nil, fmt.Errorf("%w: catalogue: %v", ErrSearchFailed, err)
	}
	return t, nil
}

// reviewRows are all releases of a review.
func reviewRows(found core.KeepReview) []core.Release {
	rows := slices.Clone(found.Eligible)
	for _, r := range found.RuledOut {
		rows = append(rows, r.Release)
	}
	return rows
}

// savedNZBs is which NZBs among rows, which it may change, are stored, by release
// ID; nil when that is not known.
func (s Service) savedNZBs(ctx context.Context, rows []core.Release) map[string]bool {
	rows = slices.DeleteFunc(rows, func(r core.Release) bool { return r.Protocol != core.ProtocolUsenet })
	if len(rows) == 0 || s.SavedNZBs == nil {
		return nil
	}
	out := make(map[string]bool, len(rows))
	for some := range slices.Chunk(rows, 1000) { // a statement has several parameters for each
		saved, err := s.SavedNZBs(ctx, some)
		if err != nil || len(saved) != len(some) {
			return nil
		}
		for i, r := range some {
			out[r.ID] = saved[i]
		}
	}
	return out
}

// reviewOutcome maps the search's verdict (core.KeepReview.Verdict, the
// one rule) to whether the list is partial or why nothing is stored.
func reviewOutcome(found core.KeepReview, err error) (partial bool, _ error) {
	switch found.Verdict(err) {
	case core.KeepReviewComplete:
		return false, nil
	case core.KeepReviewPartial:
		return true, nil
	case core.KeepReviewPinned:
		return false, ErrPinned
	case core.KeepReviewNoAnswer:
		return false, fmt.Errorf("%w: the search was incomplete and no indexer returned a torrent", ErrSearchFailed)
	}
	// The cause stays out of the chain: a search error is never a missing
	// keep or another code.
	return false, fmt.Errorf("%w: %v", ErrSearchFailed, err)
}

// fitCandidates encodes the two columns of a title's own list (fitList).
func fitCandidates(rows *candidateRows, choices []candidateChoice) ([]byte, []byte, error) {
	return fitList(rows, &rows.Eligible, &rows.RuledOut, &rows.Omitted, choices)
}

// fitList encodes a list and its choices, dropping rows from the end (ruled
// out first, then eligible with their choices) until the whole stored row
// fits maxCandidateBytes, and counts what it drops.
func fitList[R any, C interface{ row() int }](list any, eligible, ruledOut *[]R, omitted *int, choices []C) ([]byte, []byte, error) {
	for {
		rawRows, err := json.Marshal(list)
		if err != nil {
			return nil, nil, err
		}
		rawChoices, err := json.Marshal(choices)
		if err != nil {
			return nil, nil, err
		}
		if len(rawRows)+len(rawChoices) <= maxCandidateBytes {
			return rawRows, rawChoices, nil
		}
		switch {
		case len(*ruledOut) > 0:
			*ruledOut = (*ruledOut)[:len(*ruledOut)-1]
		case len(*eligible) > 0:
			last := len(*eligible) - 1
			*eligible = (*eligible)[:last]
			choices = slices.DeleteFunc(choices, func(c C) bool { return c.row() == last })
		default:
			return nil, nil, fmt.Errorf("keep: an empty candidate list exceeds %d bytes", maxCandidateBytes)
		}
		*omitted++
	}
}

// byteRoom is what is left of a size limit as rows are added. Nothing fits
// after a row that did not.
type byteRoom int

func (n *byteRoom) fits(v any) bool {
	if *n >= 0 {
		b, _ := json.Marshal(v)
		*n -= byteRoom(len(b) + 1)
	}
	return *n >= 0
}

func changedErr(changed bool) error {
	if changed {
		return ErrChanged
	}
	return nil
}

// candidateList bounds the review to maxEligible eligible and maxRuledOut
// ruled-out rows within maxCandidateBytes, dropping from the end, and gives
// each eligible row with a source a token. Ranks count every row the search
// gave, so they stay true when rows are dropped.
func candidateList(found core.KeepReview, held holdings) (candidateRows, []candidateChoice) {
	rows := candidateRows{NonTorrents: found.NonTorrents, HeldIncomplete: !held.complete, Omitted: found.Unlisted,
		Eligible: []storedCandidate{}, RuledOut: []storedCandidate{}}
	var choices []candidateChoice
	room := byteRoom(maxCandidateBytes)
	for i, r := range found.Eligible {
		c := describe(r, held)
		c.Rank = i + 1
		var choice *candidateChoice
		// The matcher refuses a pick without a source for good.
		if r.IndexerID != "" {
			choice = &candidateChoice{Token: rand.Text(), Row: len(rows.Eligible), Choice: Choice{Version: 1, Protocol: c.Protocol, Source: r.IndexerID, Release: r.ID, Content: r.InfoHash, Private: r.Private}}
			if r.Target != nil {
				b, _ := json.Marshal(r.Target)
				choice.Choice.Target = string(b)
			}
		}
		if i >= maxEligible {
			rows.Omitted += len(found.Eligible) - i
			break
		}
		if !room.fits(c) || choice != nil && !room.fits(choice) {
			// Nothing after a row that does not fit is kept.
			rows.Omitted += len(found.Eligible) - i
			break
		}
		rows.Eligible = append(rows.Eligible, c)
		if choice != nil {
			choices = append(choices, *choice)
		}
	}
	for i, r := range found.RuledOut {
		c := describe(r.Release, held)
		c.Rank, c.Reason = len(found.Eligible)+i+1, r.Reason.Known()
		if i >= maxRuledOut || !room.fits(c) {
			rows.Omitted += len(found.RuledOut) - i
			break
		}
		rows.RuledOut = append(rows.RuledOut, c)
	}
	if choices == nil {
		choices = []candidateChoice{}
	}
	return rows, choices
}

// describe is the display of a release, every text through SafeName.
func describe(r core.Release, held holdings) storedCandidate {
	info := r.Info
	c := storedCandidate{Release: r.ID, Content: r.TorrentInfoHash(), Candidate: Candidate{
		Name: SafeName(r.Name), Source: SafeName(r.Indexer), Size: r.Size, PublishedAt: r.PubDate,
		Quality: Quality{Height: info.Height, Source: string(info.Source), VideoCodec: info.VideoCodec, HDR10: info.HDR10,
			DolbyVision: info.DolbyVision, AudioCodec: info.AudioCodec, Atmos: info.Atmos, Channels: info.Channels,
			Edition: info.Edition, Group: info.Group, Languages: info.Languages},
	}}
	if r.Origin != nil {
		c.Origin = SafeName(r.Origin.Label)
	}
	if r.Protocol == core.ProtocolUsenet {
		c.Protocol = UsenetProtocol
	}
	c.Held = held.of(c.Protocol, c.Release, c.Content)
	c.Candidate = safeCandidate(c.Candidate)
	return c
}

// of is what is there of a release with this ID and this info hash.
func (h holdings) of(protocol, id, content string) string {
	stored, looked := h.saved[id]
	switch on := h.on[content]; {
	case protocol == UsenetProtocol && stored:
		return HeldYes
	case protocol == UsenetProtocol && looked:
		return HeldNone
	case protocol == UsenetProtocol || content == "":
	case slices.ContainsFunc(on, func(p Place) bool { return p.Finished }):
		return HeldYes
	case len(on) > 0:
		return HeldPending
	case h.complete:
		return HeldNone
	}
	return HeldUnknown
}

// safeCandidate passes every text of c through SafeName and bounds its
// languages; it runs when a row is stored and again when it is read.
func safeCandidate(c Candidate) Candidate {
	q := &c.Quality
	for _, s := range []*string{&c.Name, &c.Source, &c.Origin, &q.Source, &q.VideoCodec, &q.AudioCodec, &q.Channels, &q.Edition, &q.Group} {
		if *s != "" {
			*s = SafeName(*s)
		}
	}
	if c.Name, c.NameHidden = ShownName(c.Name); c.NameHidden {
		// Free-form text parsed from a hidden name could carry the part
		// that hid it (a URL's tail read as the group): only the parser's
		// fixed vocabulary and numbers stay.
		q.Edition, q.Group = "", ""
	}
	var langs []string
	for _, l := range q.Languages {
		if len(langs) < maxLanguages && len(l) <= 32 && SafeName(l) == l {
			langs = append(langs, l)
		}
	}
	q.Languages = langs
	return c
}

// bindingRevision is the title's binding revision.
func (s *Store) bindingRevision(ctx context.Context, id int64, key core.RatingKey) (int64, error) {
	var r int64
	err := s.db.QueryRowContext(ctx, `SELECT revision FROM keep_bindings WHERE keep_id=? AND title_key=?`, id, key).Scan(&r)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return r, err
}

// strictPin reports a strict pin on the title that counts, as Page reads pins.
func (s *Store) strictPin(ctx context.Context, key core.RatingKey) (bool, error) {
	var yes bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM resolver_pins WHERE rating_key=? AND fallback=0)`, key).Scan(&yes)
	return yes && !s.pinBlocked(key), err
}

// candidates reads the stored review of one film or episode with the
// binding it is judged against.
func (s *Store) candidates(ctx context.Context, key core.RatingKey, version string) (Candidates, error) {
	if ok, err := s.applied(ctx, "keep", 22); err != nil || !ok {
		return Candidates{}, cmp.Or(err, ErrPending)
	}
	rows, err := s.pressedRows(ctx, key, version)
	if err != nil {
		return Candidates{}, err
	}
	l, err := s.titleList(ctx, rows[0], key)
	if err != nil {
		return Candidates{}, err
	}
	pinned, err := s.strictPin(ctx, key)
	if err != nil {
		return Candidates{}, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return Candidates{}, err
	}
	out := l.view(now)
	out.Pinned = pinned
	return out, nil
}

// storedList is a candidate list as it is stored, a title's own or its part of
// its season's, with what the list is judged against now.
type storedList struct {
	keep             Keep
	binding          int64  // the binding's revision
	release, content string // what it holds
	stamp            candidateStamp
	rows             candidateRows
	choices          []candidateChoice
}

// errListUnreadable is a stored list that does not decode: it offers no choice.
var errListUnreadable = errors.New("keep: unreadable candidate list")

// titleList reads the title's own list; ErrNotFound without a binding.
func (s *Store) titleList(ctx context.Context, k Keep, key core.RatingKey) (storedList, error) {
	l := storedList{keep: k}
	var rawRows, rawChoices sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT b.revision,b.release_id,COALESCE(h.content_key,''),c.keep_revision,c.binding_revision,c.profile,c.checked_at,c.candidates,c.choices
 FROM keep_bindings b LEFT JOIN keep_holds h ON h.id=b.hold_id LEFT JOIN keep_candidates c ON c.keep_id=b.keep_id AND c.title_key=b.title_key
 WHERE b.keep_id=? AND b.title_key=?`, k.ID, key).Scan(&l.binding, &l.release, &l.content, &l.stamp.keepRevision, &l.stamp.bindingRevision, &l.stamp.profile, &l.stamp.checked, &rawRows, &rawChoices)
	if errors.Is(err, sql.ErrNoRows) {
		return l, ErrNotFound
	}
	if err != nil || !l.stamp.checked.Valid {
		return l, err
	}
	if err := errors.Join(json.Unmarshal([]byte(rawRows.String), &l.rows), json.Unmarshal([]byte(rawChoices.String), &l.choices)); err != nil {
		return l, fmt.Errorf("%w: %v", errListUnreadable, err)
	}
	return l, nil
}

// view is the list as a response shows it at now, with a token on each
// eligible row while the list is ready.
func (l storedList) view(now time.Time) Candidates {
	out := Candidates{State: CandidatesNone, Eligible: []Candidate{}, RuledOut: []Candidate{}}
	if !l.stamp.checked.Valid {
		return out
	}
	rows := l.rows
	out.SearchedAt, out.Profile = fromMS(l.stamp.checked.Int64), l.stamp.profile.String
	out.PickableUntil = out.SearchedAt.Add(candidateWindow)
	out.Partial, out.Coverage, out.HeldIncomplete, out.NonTorrents, out.Omitted = rows.Partial, rows.Coverage, rows.HeldIncomplete, rows.NonTorrents, rows.Omitted
	out.State = candidateState(l.keep, l.binding, l.stamp, now)
	tokens := map[int]string{}
	if out.State == CandidatesReady {
		for _, c := range l.choices {
			tokens[c.Row] = c.Token
		}
	}
	view := func(stored []storedCandidate, eligible bool) []Candidate {
		list := make([]Candidate, 0, len(stored))
		for i, sc := range stored {
			c := safeCandidate(sc.Candidate)
			same := sc.Content == l.content
			if c.Protocol == UsenetProtocol {
				same = hasID(l.content, "nzb:") // its key is only known once it is stored
			}
			c.Token, c.Current = "", l.content != "" && sc.Release == l.release && same
			if eligible {
				c.Token, c.Reason = tokens[i], ""
			} else {
				c.Reason = c.Reason.Known()
			}
			list = append(list, c)
		}
		return list
	}
	out.Eligible, out.RuledOut = view(rows.Eligible, true), view(rows.RuledOut, false)
	return out
}

// choice is the release that token names at now, with its display row;
// ErrChoiceStale unless the list is ready and has it.
func (l storedList) choice(token string, now time.Time) (Choice, Candidate, error) {
	if candidateState(l.keep, l.binding, l.stamp, now) == CandidatesReady {
		for _, c := range l.choices {
			if c.Token == token && c.Row >= 0 && c.Row < len(l.rows.Eligible) {
				return c.Choice, safeCandidate(l.rows.Eligible[c.Row].Candidate), nil
			}
		}
	}
	return Choice{}, Candidate{}, ErrChoiceStale
}

// candidateStamp is what a stored list was searched under.
type candidateStamp struct {
	keepRevision, bindingRevision sql.NullInt64
	profile                       sql.NullString
	checked                       sql.NullInt64
}

// candidateState is the one rule for a stored list's state against the
// keep and the binding revision now: stale once the keep revision, profile
// or binding revision changed, expired from candidateWindow after the
// search by the database clock (or with the clock behind it), else ready.
func candidateState(k Keep, binding int64, c candidateStamp, now time.Time) string {
	if !c.checked.Valid {
		return CandidatesNone
	}
	switch age := now.Sub(fromMS(c.checked.Int64)); {
	case c.keepRevision.Int64 != k.Revision || c.profile.String != k.Profile || c.bindingRevision.Int64 != binding:
		return CandidatesStale
	case age < 0 || age >= candidateWindow:
		return CandidatesExpired
	}
	return CandidatesReady
}

// reviewedAt reads when each binding where (on keep_bindings b, with args)
// selects was last reviewed, without its list. Before keep/22 none was.
func (s *Store) reviewedAt(ctx context.Context, where string, args ...any) (map[[2]int64]time.Time, error) {
	out := map[[2]int64]time.Time{}
	if ok, err := s.applied(ctx, "keep", 22); err != nil || !ok {
		return out, err
	}
	err := s.each(ctx, `SELECT b.keep_id,b.title_key,c.checked_at FROM keep_bindings b JOIN keep_candidates c ON c.keep_id=b.keep_id AND c.title_key=b.title_key`+where, func(rows *sql.Rows) error {
		var id, key, at int64
		err := rows.Scan(&id, &key, &at)
		out[[2]int64{id, key}] = fromMS(at)
		return err
	}, args...)
	return out, err
}

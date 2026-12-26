package debrid

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// HeldItem names one item already on one account: the provider entry, the
// credential fingerprint the item was recorded under, the provider's item
// id, the torrent's info hash, and the exact file (its path, compared in
// Keep's form, see keepPath, and its size).
type HeldItem struct {
	ProviderID   string
	CredentialFP string
	ItemID       string
	InfoHash     string
	Path         string
	Size         int64
	// Title is the title the item is opened for: Keep's chooser checks the
	// recorded file against it (KeepChoose). Nil checks without a title.
	Title *core.Title
	// ReleaseName is the release name the file was chosen under, which that
	// check reads. Empty reads the release's own.
	ReleaseName string
	seasons     []int // HeldChoice.Seasons
}

// ErrHeldUnavailable means the recorded item cannot be opened as recorded:
// the account is no longer configured with those credentials, is paused,
// refuses the torrent or has a removal of the item registered; the item is
// gone, names another id or hash, is not finished, or lacks the file, holds
// it ambiguously or not selected; the release names another file; the
// provider failed; the link is another size or not usable now; or the time
// ran out (the caller's context error is wrapped too). A kind that cannot
// open an item this way wraps ErrUnsupported as well.
var ErrHeldUnavailable = errors.New("debrid: the recorded item cannot be opened as recorded")

func heldUnavailable(reason string, err error) error {
	if err == nil {
		return fmt.Errorf("%w: %s", ErrHeldUnavailable, reason)
	}
	return fmt.Errorf("%w: %s: %w", ErrHeldUnavailable, reason, err)
}

// HeldOpenReasons names every outcome HeldOpenReason reports.
var HeldOpenReasons = []string{"time", "unsupported", "file-missing", "gone", "other-item", "not-ready", "not-selected",
	"ambiguous", "not-chosen", "wrong-file", "auth", "refused", "link", "unavailable"}

// HeldOpenReason names, from HeldOpenReasons, why an open of a recorded
// item failed. Anything not named otherwise is "unavailable".
func HeldOpenReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "time"
	case errors.Is(err, ErrUnsupported):
		return "unsupported"
	case errors.Is(err, errFileMissing):
		return "file-missing"
	case errors.Is(err, errKeepItemGone):
		return "gone"
	case errors.Is(err, errHeldOtherItem):
		return "other-item"
	case errors.Is(err, errHeldNotReady):
		return "not-ready"
	case errors.Is(err, errHeldNotSelected):
		return "not-selected"
	case errors.Is(err, errHeldAmbiguous):
		return "ambiguous"
	case errors.Is(err, errHeldNotChosen):
		return "not-chosen"
	case errors.Is(err, core.ErrWrongContent):
		return "wrong-file"
	case errors.Is(err, ErrAuth):
		return "auth"
	case errors.Is(err, ErrBlocked):
		return "refused"
	case errors.Is(err, errHeldLinkSize), errors.Is(err, errHeldLinkStale), errors.Is(err, errKeepLinkRefused):
		return "link"
	}
	return "unavailable"
}

// HeldItemGone reports that the recorded item is not on its account: its
// read by id got the provider's own no-such-item answer. Always false for a
// kind without such an answer. HeldOpenReason says "gone" for the same
// errors and no others.
func HeldItemGone(err error) bool { return errors.Is(err, errKeepItemGone) }

// FetchHeld returns the playback payload of rel from the recorded item
// only (see Service.OpenHeld). Every call opens on its own: nothing is
// shared between callers.
func (x *Indexer) FetchHeld(ctx context.Context, rel core.Release, item HeldItem) ([]byte, error) {
	if x == nil || x.svc == nil {
		return nil, ErrNoProvider
	}
	return x.svc.OpenHeld(ctx, rel, item)
}

// OpenHeld returns the playback payload of rel from item and nothing else:
// one read of the item by id on its own account, then the provider's
// ordinary link request for the file. It never adds, re-adds, selects,
// removes, follows a queued download, lists the account or asks another
// account, and it changes no state of Ether's own: no stored payload, cache
// verdict, remembered answer (read without changing its recency), list
// entry, recent link, take-up or breaker observation. Its requests are
// ordinary provider requests all the same: they count in the account's API
// counters, use the shared reader window, and a throttled answer publishes
// the account's backoff, as for any caller.
//
// The item counts only when the provider names the same id and hash, the
// item is finished, exactly one file of everything the provider lists for
// it has the recorded path and size and an id no other file has (on
// Real-Debrid, selected), that file can be linked, rel does not contradict
// it, and the link is that file's, reports no other size, and is usable now
// (not inside the refresh margin). The account must be the configured one
// with the recorded credentials, not paused, with no refusal of the hash or
// the file and no removal of the item registered: one gate checks all of it
// before the slot, after the slot wait, before the link request, and last
// before the answer is accepted. The account's slot is taken as an ordinary
// Play acquisition takes it. Any other outcome is ErrHeldUnavailable (with
// ErrUnsupported for a kind that cannot keep this contract, or the caller's
// context error when its time ran out).
//
// The caller passes the release the item was bound from, whose file Keep
// itself chose under that release's target. OpenHeld verifies every target
// field that can be checked against a path (episode and title identity, an
// exact file, a file selector) and does not arbitrate a file index or a
// choice made among the item's files; a test classifies every target field
// so a new one cannot go unnoticed.
func (s *Service) OpenHeld(ctx context.Context, rel core.Release, item HeldItem) ([]byte, error) {
	if s == nil {
		return nil, ErrNoProvider
	}
	if err := ctx.Err(); err != nil {
		return nil, heldUnavailable("the time ran out", err)
	}
	hash := strings.ToLower(strings.TrimSpace(item.InfoHash))
	path := keepPath(item.Path)
	switch {
	case rel.ExecutablePayload || releaseparse.HasExecutableName(rel):
		return nil, heldUnavailable("release", core.ErrNotMediaFile)
	case rel.Protocol != core.ProtocolTorrent || !reInfoHash.MatchString(hash) || !strings.EqualFold(strings.TrimSpace(rel.InfoHash), hash):
		return nil, heldUnavailable("the release is not this torrent", nil)
	case path == "" || strings.Contains(path, "://") || item.Size <= 0:
		return nil, heldUnavailable("no exact file recorded", nil)
	}
	e := s.entryByID(item.ProviderID)
	if e == nil || !s.heldCurrent(e, item) {
		return nil, heldUnavailable("the account is not configured with the recorded credentials", nil)
	}
	if !keepPolicyOf(e.p).opens {
		return nil, heldUnavailable(e.config().Kind+" cannot open a recorded item", ErrUnsupported)
	}
	id := strings.TrimSpace(item.ItemID)
	if id != item.ItemID || !heldItemID(e.p, id) {
		return nil, heldUnavailable("the item id cannot be addressed", nil)
	}
	g := heldGate{s: s, e: e, rel: rel, item: item, hash: hash}
	if err := g.check(ctx, ctx, nil, nil); err != nil {
		return nil, err
	}
	if err := e.acquire(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, heldUnavailable("the time ran out", ctx.Err())
		}
		return nil, heldUnavailable("the account", err)
	}
	defer e.release()
	// The slot wait may have outlived the configuration, or a refusal or a
	// removal may have come meanwhile.
	if err := g.check(ctx, ctx, nil, nil); err != nil {
		return nil, err
	}
	magnet := rel.TorrentMagnet()
	if magnet == "" {
		magnet = bareMagnet(hash)
	}
	// The payload names the recorded file outright, what it was chosen by,
	// and the account the item was opened on: a relink is refused on any
	// other.
	choice := HeldChoice{Name: cmp.Or(item.ReleaseName, rel.Name)}
	if rel.Target != nil {
		choice.Target = *rel.Target
	}
	if t := item.Title; t != nil {
		choice.Type, choice.Season, choice.Episode, choice.Absolute = t.Type, t.Season, t.Episode, t.AbsoluteEpisode
	}
	target := choice.Target
	target.ExactFile = path
	p, err := g.open(ctx, Payload{Key: payloadKey(rel), ReleaseID: rel.ID, InfoHash: hash, Magnet: magnet, Private: rel.Private, Target: &target, Release: rel.Name,
		Held: true, HeldAccount: e.accountFP(), HeldChoice: &choice, Provider: item.ProviderID, Kind: e.config().Kind, TorrentID: id, Path: path, Size: item.Size}, nil)
	if err != nil {
		return nil, err
	}
	// Encode drops a marshal error; a payload it cannot carry is no answer.
	if _, err := json.Marshal(p); err != nil {
		return nil, heldUnavailable("the payload cannot be encoded", err)
	}
	return p.Encode(), nil
}

// open reads the item p names once, whole, asks for the link of its file,
// and returns p with that file and link: the open of a recorded item and
// every renewal of its link, each with Keep's own choice of the file.
// asked, when set, is told the outcome and whether the provider itself failed.
// It failed when it gave no answer, refused the sign-in, reached its rate
// limit, or sent a server error that says nothing about the item or its link.
// The caller holds the account's slot and has passed the gate.
func (g heldGate) open(ctx context.Context, p Payload, asked func(err error, failed bool)) (Payload, error) {
	s, e := g.s, g.e
	cfg := e.config()
	timeout := providerOpTimeout
	if cfg.Kind == config.DebridDebridge {
		timeout = debridgeStreamTimeout + 10*time.Second // as for a stream of any other Play
	}
	octx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	octx = context.WithValue(octx, diagnosticKey{}, diagnosticOf(octx, s.log, cfg, p.Release, g.hash))
	octx = withTrackerRedaction(octx, p.Magnet)
	octx, whole := withKeepWhole(octx)
	there := false // the torrent, whatever comes of the link
	f, dl, err := openHeldItem(octx, e.p, p.TorrentID, g.hash, keepPath(p.Path), p.Size, func(files []File, at int) error {
		there = true
		if err := guardProviderFiles(cfg.APIKey, files); err != nil {
			return err
		}
		if err := heldChosen(files, at, g.rel, g.item); err != nil {
			return err
		}
		return g.check(ctx, octx, &files[at], nil)
	})
	if keepServerOf(e.p) != nil {
		heard := err
		if there {
			heard = nil
		}
		e.keepKnown().hearFiles(g.hash, heard, s.now())
	}
	if err == nil {
		err = guardProviderURL(cfg.APIKey, dl.URL, true)
	}
	if err != nil {
		scrubProviderError(octx, &err, cfg.APIKey)
	}
	if asked != nil {
		// A server error whose body says something about the item or its link
		// carries what it says; one that says nothing stays ErrTransport.
		asked(err, whole.failed.Load() && errors.Is(err, ErrTransport) || errors.Is(err, ErrAuth) || errors.Is(err, ErrRateLimited))
	}
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return p, heldUnavailable("the time ran out", ctx.Err())
		case errors.Is(err, ErrHeldUnavailable):
			return p, err
		}
		return p, heldUnavailable("the item", err)
	}
	if dl.Size > 0 && dl.Size != f.Size {
		return p, heldUnavailable("the item", errHeldLinkSize)
	}
	out := p
	out.FileID, out.Path, out.Size, out.Link, out.Zip = f.ID, f.Path, f.Size, f.Link, f.Zip
	out.URL, out.Expires, out.RefreshAt, out.noCache, out.OnReplayEdge, out.Redirectable = dl.URL, dl.Expires, dl.refreshAt, dl.noCache, false, dl.redirectable
	out.TorBoxTokenHost = dl.torBoxTokenHost
	s.attestProviderLink(e.p, &out)
	// Everything again, then the caller's time, then the link's freshness:
	// nothing runs between that and the return.
	if err := g.check(ctx, octx, &f, &out); err != nil {
		return p, err
	}
	return out, nil
}

// relinkHeld renews a held payload's link by opening its item again, under
// the open's own checks: the provider may have changed what the recorded
// item or file id names since. It stores nothing and never adds. An answer
// about the item or its link, however odd and with whatever status, does not
// count towards the account's pause: only the provider failing does.
func (s *Service) relinkHeld(ctx context.Context, e *entry, p Payload, validate func(Payload) error) (Payload, error) {
	if !heldRelinkAllowed(e, p) {
		return p, fmt.Errorf("%w: the provider id now names another account than the kept item was opened on", core.ErrSourceUnavailable)
	}
	c := p.HeldChoice
	if c == nil {
		return p, fmt.Errorf("%w: the kept stream does not say what its file was chosen by", core.ErrSourceUnavailable)
	}
	g := heldGate{s: s, e: e, hash: strings.ToLower(p.InfoHash),
		rel: core.Release{Name: p.Release, Target: &c.Target},
		item: HeldItem{ProviderID: p.Provider, CredentialFP: p.HeldAccount, ItemID: p.TorrentID, ReleaseName: c.Name, seasons: c.Seasons,
			Title: &core.Title{Type: c.Type, Season: c.Season, Episode: c.Episode, AbsoluteEpisode: c.Absolute}}}
	out, err := func() (Payload, error) {
		if err := e.acquire(ctx); err != nil {
			return p, err
		}
		defer e.release()
		if err := g.check(ctx, ctx, nil, nil); err != nil { // the slot wait included
			return p, err
		}
		start := s.now()
		return g.open(ctx, p, func(err error, failed bool) {
			switch {
			case err == nil:
				s.observe(e, nil)
				s.noteLatency(e.config().ID, func(l *Latency) { l.LinkMs = ewma(l.LinkMs, ms(s.now().Sub(start)), l.Samples == 0) })
			case ctx.Err() == nil && failed: // the caller's budget is not a provider failure
				s.observe(e, err)
			}
		})
	}()
	if err != nil {
		if errors.Is(err, ErrHeldUnavailable) {
			err = fmt.Errorf("%w: %w", core.ErrSourceUnavailable, err)
		}
		return p, err
	}
	e.count(func(st *ProviderStats) { st.LinksRefreshed++ })
	if validate != nil {
		if err := validate(out); err != nil {
			return out, err
		}
	}
	return out, nil
}

// heldFileFits reports that target does not contradict the file at
// filePath: the checks a stored payload's reuse makes (episode, cour and
// title identity), then the fields that name a file outright.
func heldFileFits(filePath string, target *core.ReleaseTarget) bool {
	return fileIdentityMatches(File{Path: filePath}, target) && chosenFileMatchesTarget(filePath, target) && heldTargetFile(filePath, target)
}

// heldChosen is Keep's chooser on the item's complete file list: the
// recorded file at files[at] must be the file Keep binds for the title,
// under the release name it was chosen under (HeldItem.ReleaseName).
// A file picked by hand that the chooser would not take under the title's
// own target is refused here too.
func heldChosen(files []File, at int, rel core.Release, item HeldItem) error {
	if item.ReleaseName != "" {
		rel.Name = item.ReleaseName
	}
	list := make([]File, len(files))
	for i, f := range files {
		list[i] = File{Path: f.Path, Size: f.Size}
	}
	chosen, err := keepChoose(list, rel, item.Title, item.seasons)
	if err != nil || chosen.Path != list[at].Path {
		return heldUnavailable("Keep's chooser takes another file", errHeldNotChosen)
	}
	return nil
}

// heldTargetFile reports that target does not name another file than the
// one at filePath, for the target fields that name a file outright: its
// exact file and its file selector, each read as the playback selector reads
// it for a one-file list.
func heldTargetFile(filePath string, target *core.ReleaseTarget) bool {
	if target == nil {
		return true
	}
	return heldExactFile(filePath, target.ExactFile) &&
		(target.FileSelector == nil || target.FileSelector.Best([]string{filePath}, true) >= 0)
}

// heldExactFile reports that a target's exact file names the file at
// filePath, as the playback selector's exact-file match reads it (ChooseFile):
// either slash, a leading slash, and a root folder present on one side only
// are tolerated, and a bare name matches the file's base name. No exact file
// matches any file.
func heldExactFile(filePath, exact string) bool {
	want := strings.ReplaceAll(exact, "\\", "/")
	if want == "" {
		return true
	}
	name := strings.TrimPrefix(strings.ReplaceAll(filePath, "\\", "/"), "/")
	want = strings.TrimPrefix(want, "/")
	if name == want || strings.HasSuffix(name, "/"+want) || strings.HasSuffix(want, "/"+name) {
		return true
	}
	return !strings.Contains(want, "/") && path.Base(name) == want
}

// heldCurrent reports that e is still the configured entry for the
// provider id, enabled, with the recorded credentials.
func (s *Service) heldCurrent(e *entry, item HeldItem) bool {
	return s.entryByID(item.ProviderID) == e && e.config().Enabled && item.CredentialFP != "" && e.accountFP() == item.CredentialFP
}

// heldGate is the one check of everything that refuses an open, run at every
// point: before the slot, after the slot wait, before the link request (the
// file known) and before the answer is accepted (the payload known too).
type heldGate struct {
	s    *Service
	e    *entry
	rel  core.Release
	item HeldItem
	hash string
}

// check reads, without changing, what refuses the open. The reads that can
// wait come first: the remembered refusal of the hash and, once the file is
// known, of the file. Then, with nothing that can wait between them and the
// return, the checks of what is in memory: the entry still configured as
// recorded (id, enabled, credentials), the account's cooldown or breaker
// pause, a refusal of the hash held by the entry, a removal of the item
// registered on this node, a release that names another file, a media pause
// (for the link's host too, once known), the caller's time and the open's
// own, and, with a payload, the link's freshness last. Reads use rctx (the
// open's own deadline once it has one); ctx is the caller's.
func (g heldGate) check(ctx, rctx context.Context, f *File, p *Payload) error {
	timeUp := func() error {
		for _, c := range []context.Context{ctx, rctx} {
			if err := c.Err(); err != nil {
				return heldUnavailable("the time ran out", err)
			}
		}
		return nil
	}
	if err := timeUp(); err != nil {
		return err
	}
	s, e := g.s, g.e
	// The reads that can wait.
	if e.api != nil {
		if err := heldRefusal(rctx, e.api, g.hash); err != nil {
			return heldUnavailable("the torrent is refused", err)
		}
		if f != nil && heldReadAnswer(rctx, e.api, fileAnswerKey(g.hash, f.Path, f.Size, f.ID), e.api.now()).verdict == answerBlockedFile {
			return heldUnavailable("the file is refused", ErrBlockedFile)
		}
	}
	// From here on nothing waits.
	if !s.heldCurrent(e, g.item) {
		return heldUnavailable("the account is not configured with the recorded credentials", nil)
	}
	if err := e.blocked(s.now()); err != nil {
		return heldUnavailable("the account is paused", err)
	}
	if e.refusesHash(g.hash) {
		return heldUnavailable("the torrent is refused", ErrBlockedHash)
	}
	if s.heldRemoval(e, g.item.ItemID) {
		return heldUnavailable("a removal of the item is registered", nil)
	}
	if f != nil && !heldFileFits(f.Path, g.rel.Target) {
		return heldUnavailable("the release names another file", core.ErrWrongContent)
	}
	link := ""
	if p != nil {
		link = p.URL
	}
	if err := s.checkMediaPaused(e.config().ID, link); err != nil {
		return heldUnavailable("the account's media is paused", err)
	}
	if err := timeUp(); err != nil {
		return err
	}
	if p != nil {
		switch {
		case !s.fresh(*p):
			// Playback would refresh it, through the ordinary path, before
			// its first read.
			return heldUnavailable("the link is not usable now", errHeldLinkStale)
		case p.Expires.After(s.now().Add(heldLinkLifeLimit)):
			// No provider's link lives this long: an expiry in the wrong unit.
			return heldUnavailable("the link's expiry cannot be read", errHeldLinkStale)
		}
	}
	return nil
}

// heldRefusal is the remembered refusal acquireOn meets for an item named by
// id: a refused or too large torrent (a cold answer does not refuse a named
// item).
func heldRefusal(ctx context.Context, p *accountPacer, hash string) error {
	a := heldReadAnswer(ctx, p, answerKey{hash: hash}, p.now())
	if a.verdict == answerCold {
		return nil
	}
	return a.refusal()
}

// heldRemoval reports a delete of the item registered on this node: pending
// or running, taken up or not, a trial being removed, or one already
// removed. It reads only.
func (s *Service) heldRemoval(e *entry, id string) bool {
	key := leaseKey{e.config().ID, id}
	s.playTrialsMu.Lock()
	defer s.playTrialsMu.Unlock()
	if trial := s.playTrials[key]; trial != nil && trial.removing {
		return true
	}
	if s.removedTrials != nil && s.removedTrials.Contains(key) {
		return true
	}
	return s.pendingRemovals[removalKey{e.accountFP(), id}] != nil || s.pendingRemovals[removalKey{"", id}] != nil
}

// heldReadAnswer is the gate's read of a remembered answer (a test may
// stand in for it to act while the read waits).
var heldReadAnswer = heldAnswer

// heldLinkLifeLimit bounds how far ahead a link's expiry may lie. Provider
// links live hours to days; an expiry beyond this is read in the wrong unit
// (milliseconds taken as seconds) and could not be carried by the payload.
const heldLinkLifeLimit = 366 * 24 * time.Hour

// heldAnswer is accountPacer.answer without the recency change: the same
// row read, then the remembered answer by Peek, under the same expiry and
// missing-row rules. Files are left out (the open does not use them).
func heldAnswer(ctx context.Context, p *accountPacer, key answerKey, now time.Time) learnedAnswer {
	key.hash = strings.ToLower(key.hash)
	if key.hash == "" || len(key.hash) > 128 {
		return learnedAnswer{}
	}
	var a learnedAnswer
	var missing bool
	if p.answers != nil && p.answers.db != nil {
		var at int64
		err := p.answers.db.QueryRowContext(ctx, `SELECT verdict,torrent_id,expires_at,retry_after FROM debrid_answers
WHERE account=? AND info_hash=? AND file_key=? AND expires_at>?`, p.identity, key.hash, key.file, now.Unix()).
			Scan(&a.verdict, &a.torrentID, &at, &a.retryAfter)
		if err == nil {
			a.expires = time.Unix(at, 0)
			return a
		}
		missing = errors.Is(err, sql.ErrNoRows)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.learned != nil {
		a, _ = p.learned.Peek(key)
		if now.Before(a.expires) && (!missing || a.needsReconciliation()) {
			a.files = nil
			return a
		}
	}
	return learnedAnswer{}
}

// reHeldFileID is a file id's canonical spelling where a provider sends it
// as a JSON number (TorBox): zero or digits without a leading zero.
var reHeldFileID = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,18})$`)

var (
	errHeldOtherItem   = errors.New("debrid: the answer names another item or hash")
	errHeldNotReady    = errors.New("debrid: the item is not finished")
	errHeldNotSelected = errors.New("debrid: the file is not selected on the item")
	errHeldAmbiguous   = errors.New("debrid: the item holds the file ambiguously")
	errHeldNotChosen   = errors.New("debrid: Keep's chooser does not take the recorded file")
	errHeldLinkSize    = errors.New("debrid: the link reports another size")
	errHeldLinkStale   = errors.New("debrid: the link is expired or due for refresh")
)

// heldFile finds the one file whose path in Keep's form is the recorded
// path, with the recorded size and an id no other file of the item has. A
// second file with that path in any letter case, or a shared or missing id,
// is ambiguous; a size that differs is no match. It returns the file's
// position in files.
func heldFile(files []File, path string, size int64) (int, error) {
	at := -1
	for i, f := range files {
		if !strings.EqualFold(keepPath(f.Path), path) {
			continue
		}
		if at >= 0 || keepPath(f.Path) != path {
			return -1, errHeldAmbiguous
		}
		at = i
	}
	if at < 0 || files[at].Size != size {
		return -1, errFileMissing
	}
	for i, f := range files {
		if files[at].ID == "" || i != at && f.ID == files[at].ID {
			return -1, errHeldAmbiguous
		}
	}
	return at, nil
}

// openHeldItem is the one read of item id and the link of its file, per
// kind, through readers that forget and remember nothing. check sees the
// matched file before any link request. Only whole answers count (keepWhole):
// one in part opens nothing, and what it says against the item (gone, not
// ready, another file) is not known, so it is ErrListIncomplete.
func openHeldItem(ctx context.Context, p Provider, id, hash, path string, size int64, check func([]File, int) error) (File, DirectLink, error) {
	ctx, whole := withKeepWhole(ctx)
	asked := false // for the link, of an item just read as present
	f, dl, err := openHeldFile(ctx, p, id, hash, path, size, func(files []File, at int) error {
		if !whole.complete() {
			return ErrListIncomplete // before the link request
		}
		if err := check(files, at); err != nil {
			return err
		}
		asked = true
		return nil
	})
	if asked && errors.Is(err, ErrGone) {
		err = fmt.Errorf("%w (%v)", errKeepLinkRefused, err)
	}
	if !whole.complete() && (err == nil || heldVerdict(err)) {
		return File{}, DirectLink{}, ErrListIncomplete
	}
	return f, dl, err
}

// heldVerdict reports an error that judges the item or its file.
func heldVerdict(err error) bool {
	return slices.ContainsFunc(heldVerdicts, func(v error) bool { return errors.Is(err, v) })
}

var heldVerdicts = []error{errKeepItemGone, errFileMissing, errHeldOtherItem, errHeldNotReady, errHeldNotSelected, errHeldAmbiguous, errHeldNotChosen, errHeldLinkSize, errKeepLinkRefused, core.ErrWrongContent}

// heldRow judges the item as one of Keep's strict readers read it: a hash
// or a state the answer does not give, or gives in a way Keep cannot read,
// says nothing about the item.
func heldRow(state ObservedState, rowHash, hash string) error {
	switch {
	case rowHash == "":
		return errKeepLookupAnswer
	case !strings.EqualFold(rowHash, hash):
		return errHeldOtherItem
	case state == ObservedUnknown:
		return errKeepLookupAnswer
	case state == ObservedAwaitSelection:
		return errHeldNotSelected
	case state != ObservedFinished:
		return errHeldNotReady
	}
	return nil
}

// openHeldFile reads the item with Keep's strict readers, matches the file
// and asks for its link. The item is gone only by the provider's own answer
// that it holds no such item (keepGoneBy); any other answer without the item
// is one that cannot be read.
func openHeldFile(ctx context.Context, p Provider, id, hash, path string, size int64, check func([]File, int) error) (File, DirectLink, error) {
	none := func(err error) (File, DirectLink, error) { return File{}, DirectLink{}, err }
	pick := func(files []File) (int, error) {
		if len(files) == 0 {
			return -1, ErrListIncomplete // a finished item has files (keepFiles)
		}
		at, err := heldFile(files, path, size)
		if err != nil {
			return -1, err
		}
		if err := check(files, at); err != nil {
			return -1, err
		}
		return at, nil
	}
	if keepServerOf(p) != nil {
		return openServedFile(ctx, p, id, hash, pick)
	}
	var reply apiReply
	switch p := p.(type) {
	case *realDebrid:
		info, err := p.keepInfo(ctx, id, &reply)
		if err != nil {
			return none(keepGoneBy(p, &reply, err))
		}
		if err := heldRow(info.State, info.Row.Hash, hash); err != nil {
			return none(err)
		}
		files, err := keepRDFiles(info.Row.Files, info.Row.Links)
		if err != nil {
			return none(err)
		}
		at, err := pick(files)
		if err != nil {
			return none(err)
		}
		f := files[at]
		if !f.selected {
			return none(errHeldNotSelected)
		}
		// Unrestrict only (no item read, no forget).
		dl, err := p.link(ctx, Handle{Link: f.Link, TorrentID: id, FileID: f.ID, Path: f.Path, Size: f.Size, InfoHash: hash})
		if errors.Is(err, errRDNoLink) {
			err = errors.New(errRDNoLink.Error()) // it says nothing about the item
		}
		return f, dl, err
	case *allDebrid:
		row, err := p.keepMagnet(ctx, id, &reply)
		if err != nil {
			return none(keepGoneBy(p, &reply, err))
		}
		if err := heldRow(row.State, row.Row.Hash, hash); err != nil {
			return none(err)
		}
		files, err := p.keepMagnetFiles(ctx, id, hash, &reply)
		if err != nil {
			return none(keepGoneBy(p, &reply, err))
		}
		at, err := pick(files)
		if err != nil {
			return none(err)
		}
		f := files[at]
		if f.Link == "" {
			return none(errFileMissing)
		}
		// The file's own link: unlock only.
		dl, err := p.link(ctx, Handle{Link: f.Link, TorrentID: id, FileID: f.ID, Path: f.Path, Size: f.Size, InfoHash: hash})
		return f, dl, err
	case *offcloud:
		status, err := p.keepStatus(ctx, id, &reply)
		if err != nil {
			return none(keepGoneBy(p, &reply, err))
		}
		// The answer does not name the torrent. Keep's record of the item does
		// (KeepLookup.Names).
		if err := heldRow(classifyKeepRow(keepCloudRow{Status: status}), hash, hash); err != nil {
			return none(err)
		}
		files, err := p.keepExplore(ctx, id, nil)
		if err != nil {
			return none(keepGoneProved(err)) // its status said that it is there
		}
		for i := range files {
			files[i].ID = cmp.Or(files[i].ID, files[i].Path) // as Play's files
		}
		at, err := pick(files)
		if err != nil {
			return none(err)
		}
		f := files[at]
		if f.Link == "" {
			return none(errFileMissing)
		}
		return f, DirectLink{URL: f.Link, Size: f.Size, Expires: p.opts.Now().Add(offcloudLinkTTL)}, nil
	case *torBox:
		t, err := p.keepTorrent(ctx, id, &reply)
		if err != nil {
			return none(keepGoneBy(p, &reply, err))
		}
		if err := heldRow(t.State, t.Row.Hash, hash); err != nil {
			return none(err)
		}
		rows, err := keepTBFiles(t.Row.Files)
		if err != nil {
			return none(err)
		}
		files := make([]File, 0, len(rows))
		for _, tf := range rows {
			// Ids are compared as spelled, so only the canonical spelling
			// of a number counts: 1.0 or 01 would be another id that
			// names the same file.
			if !reHeldFileID.MatchString(tf.ID.String()) {
				return none(fmt.Errorf("torbox: file id %q is not a plain number: %w", tf.ID.String(), ErrListIncomplete))
			}
			files = append(files, File{ID: tf.ID.String(), Path: tf.Name, Size: tf.Size, MIMEType: tf.MIMEType})
		}
		at, err := pick(files)
		if err != nil {
			return none(err)
		}
		if rows[at].Zipped {
			return none(errFileMissing)
		}
		f := files[at]
		dl, err := p.heldLink(ctx, id, f.ID, f.Size)
		return f, dl, err
	case *debridLink:
		row, err := p.keepTorrent(ctx, id)
		if err != nil {
			return none(keepGoneBy(p, nil, err))
		}
		// A server under maintenance is an Unknown state (keepDLState).
		if err := heldRow(row.State, row.Row.HashString, hash); err != nil {
			return none(err)
		}
		if row.Row.IsZip {
			return none(errHeldNotReady)
		}
		rows, err := keepRows(row.Row.Files, func(f *keepDLFile) bool { return f.Name != "" })
		if err != nil {
			return none(err)
		}
		files := make([]File, 0, len(rows))
		for _, df := range rows {
			files = append(files, File{ID: df.ID, Path: df.Name, Size: df.Size, Link: df.DownloadURL})
		}
		at, err := pick(files)
		if err != nil {
			return none(err)
		}
		pct, ok := keepDLPercent(rows[at].DownloadPercent)
		if !ok {
			return none(errKeepLookupAnswer)
		}
		if pct < 100 || files[at].Link == "" {
			return none(errHeldNotReady)
		}
		f := files[at]
		return f, DirectLink{URL: f.Link, Size: f.Size, Expires: p.opts.Now().Add(debridLinkLinkTTL)}, nil
	case *torrin:
		job, err := p.keepJob(ctx, id, &reply)
		if err != nil {
			return none(keepGoneBy(p, &reply, err))
		}
		if err := heldRow(job.State, job.Row.InfoHash, hash); err != nil {
			return none(err)
		}
		// Every stream listed counts for uniqueness, linked or not.
		files, err := keepTorrinFiles(reply.body)
		if err != nil {
			return none(err)
		}
		at, err := pick(files)
		if err != nil {
			return none(err)
		}
		f := files[at]
		if f.Link == "" {
			return none(errFileMissing)
		}
		dl, err := p.streamLink(torrinJob{Streams: []torrinStream{{Name: f.ID, Size: f.Size, URL: f.Link}}}, f.ID, f.Size)
		f.Link = "" // Play asks for the job again
		return f, dl, err
	}
	return none(ErrUnsupported)
}

// heldLink is requestDL without its forgets: the link of a file on an item
// already read. An answer without a link says nothing about the item.
func (p *torBox) heldLink(ctx context.Context, torrentID, fileID string, size int64) (DirectLink, error) {
	q := url.Values{"token": {p.key}, "torrent_id": {torrentID}, "file_id": {fileID}, "zip_link": {"false"}}
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/requestdl", query: q})
	if err != nil {
		return DirectLink{}, err
	}
	var link string
	if err := json.Unmarshal(data, &link); err != nil || link == "" {
		return DirectLink{}, errors.New("torbox: requestdl returned no link")
	}
	return p.directLink(link, size)
}

// heldRelinkAllowed is the one rule every relink of a held payload passes:
// the entry is still the account and kind the item was opened on. A
// provider id reused for another account or service relinks nothing.
func heldRelinkAllowed(e *entry, p Payload) bool {
	return !p.Held || p.HeldAccount != "" && e.config().Kind == p.Kind && e.accountFP() == p.HeldAccount
}

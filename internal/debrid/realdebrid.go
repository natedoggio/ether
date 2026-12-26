package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/nzb"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Real-Debrid REST API v1 (https://api.real-debrid.com). Bearer token auth.
// Real-Debrid removed its instant-availability endpoint in late 2024, so a
// torrent counts as cached when it reaches "downloaded" within a short poll
// window after its file is selected.
//
// Endpoints used:
//
//	GET    /torrents                    offset=, limit=   -> [{id, hash, status}], X-Total-Count
//	POST   /torrents/addMagnet          form magnet=      -> {id, uri}
//	GET    /torrents/info/{id}                            -> {status, files[{id,path,bytes,selected}], links[]}
//	POST   /torrents/selectFiles/{id}   form files=1,2    -> 204
//	DELETE /torrents/delete/{id}                          -> 204
//	POST   /unrestrict/link             form link=        -> {download, filesize, filename}
//	GET    /user                                          -> {username, type, expiration}
const (
	realDebridBase    = "https://api.real-debrid.com/rest/1.0"
	realDebridLinkTTL = 12 * time.Hour
)

type realDebrid struct {
	pace *accountPacer
	key  string
	opts ProviderOptions
	list rdLists
}

func newRealDebrid(key string, opts ProviderOptions) *realDebrid {
	return &realDebrid{pace: opts.paces.forAccount("realdebrid", key, opts.Now), key: key, opts: opts.withDefaults(realDebridBase)}
}

func (p *realDebrid) accountPace() *accountPacer { return p.pace }

func (p *realDebrid) Kind() string { return "realdebrid" }

type rdError struct {
	Error     string `json:"error"`
	ErrorCode int    `json:"error_code"`
}

type rdFile struct {
	ID       int    `json:"id"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Selected int    `json:"selected"`
}

type rdInfo struct {
	ID     string   `json:"id"`
	Hash   string   `json:"hash"`
	Status string   `json:"status"`
	Files  []rdFile `json:"files"`
	Links  []string `json:"links"`
}

func (p *realDebrid) do(ctx context.Context, r apiRequest, out any) error {
	err := p.send(ctx, r, out)
	if rest, ok := strings.CutPrefix(r.path, "/torrents/"); ok && errors.Is(err, ErrGone) {
		// A torrent reported gone is dropped from the lists held: they
		// may still name it, and it may hide another copy.
		if _, id, ok := strings.Cut(rest, "/"); ok {
			if id, uerr := url.PathUnescape(id); uerr == nil && id != "" {
				p.list.forget(id)
			}
		}
	}
	return err
}

// send is do without its forget of a torrent reported gone.
func (p *realDebrid) send(ctx context.Context, r apiRequest, out any) (retErr error) {
	defer scrubProviderError(ctx, &retErr, p.key)
	_, err := pacedCall(ctx, p.pace, r, endpointClass(r) == "add", func(ctx context.Context, r apiRequest) (struct{}, error) {
		return struct{}{}, p.request(ctx, r, out)
	})
	return err
}

func (p *realDebrid) request(ctx context.Context, r apiRequest, out any) error {
	if r.method == http.MethodGet && r.path == "/torrents" && r.maxResponseBytes == 0 {
		r.maxResponseBytes = rdListPageBytes
	}
	status, body, err := call(ctx, p.opts.HTTPClient, p.opts.BaseURL, r, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+p.key)
	})
	if errors.Is(err, errAPIResponseTooLarge) {
		return fmt.Errorf("%w: %w", ErrListIncomplete, errRDListBudget)
	}
	if err != nil {
		if status != 0 {
			logProviderHTTPError(ctx, p.key, status, body)
		}
		return err
	}
	if status >= 200 && status < 300 {
		if endpointClass(r) == "add" && !keepSent(ctx) {
			if err := p.pace.noteRDAddSuccess(ctx, r.slot.waitUntil); err != nil {
				if d, ok := ctx.Value(diagnosticKey{}).(providerDiagnostic); ok {
					d.log.Warn("reset Real-Debrid add decline history", "provider", cleanDiagnostic(d.provider, p.key), "err", err)
				}
			}
		}
		if out != nil && len(body) > 0 {
			if err := decodeJSON("real-debrid", body, out); err != nil {
				return fmt.Errorf("%w: %w", ErrTransport, err)
			}
		}
		return nil
	}
	var e rdError
	_ = decodeJSON("real-debrid", body, &e)
	if endpointClass(r) == "add" && (status == http.StatusUnavailableForLegalReasons || e.ErrorCode == 35) {
		if keepSent(ctx) {
			// Keep's own wait and mark; Play's add pacing row is untouched.
			return errKeepRDDeclined
		}
		marked, started, until, err := p.pace.noteRDAddDecline(ctx, p.pace.rdClock(), r.hash, r.slot)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrTransient, err)
		}
		if started && p.pace.onAddPause != nil {
			p.pace.onAddPause()
		}
		if marked {
			return errRDAddBlockedRecorded
		}
		return p.pace.rdAddWaiting(until)
	}
	code := ""
	if e.ErrorCode != 0 {
		code = strconv.Itoa(e.ErrorCode)
	}
	logProviderResponse(ctx, p.key, status, code, e.Error)
	e.Error = cleanProviderDiagnostic(ctx, e.Error, p.key)
	err = p.classify(status, e)
	if status == http.StatusUnavailableForLegalReasons || errors.Is(err, ErrBlocked) {
		if strings.HasPrefix(r.path, "/unrestrict/") || strings.HasPrefix(r.path, "/torrents/selectFiles/") {
			return ErrBlockedFile
		}
		return ErrBlockedHash
	}
	return err
}

// classify maps Real-Debrid error codes (documented on the API page).
func (p *realDebrid) classify(status int, e rdError) error {
	msg := cleanDiagnostic(e.Error, p.key)
	if msg == "" {
		msg = http.StatusText(status)
	}
	switch e.ErrorCode {
	// Codes from the Real-Debrid API documentation.
	case 8, 9, 10, 11, 12, 13, 14, 15, 20, 22, 23, 36:
		// Bad token, permission denied, two-factor, invalid login, account
		// locked or not activated, premium only, IP not allowed, traffic
		// exhausted, fair-usage limit: the account, not the release.
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrAuth)
	case 21: // too many active downloads: no new torrent until one finishes
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrDownloadLimit)
	case 5, 18, 34: // slow down, hoster limit, too many requests
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrRateLimited)
	case 7, 24: // resource not found, file unavailable
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrGone)
	case 28, 35: // file not allowed or infringing
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrBlocked)
	case 26, 29: // upload or torrent too big
		return fmt.Errorf("real-debrid: %s: %w", msg, ErrTooLarge)
	case 30: // torrent file invalid
		return fmt.Errorf("real-debrid: %s: %w", msg, core.ErrReleaseRejected)
	case 33:
		return errDuplicateTorrent
	case 1, 2, 3, 4, 16, 31, 32, 37:
		return fmt.Errorf("real-debrid: API refused the request (code %d): %w", e.ErrorCode, ErrTransport)
	case -1, 6, 17, 19, 25, 27:
		return fmt.Errorf("real-debrid: API temporarily unavailable (code %d): %w", e.ErrorCode, ErrTransport)
	}
	return statusError("real-debrid", status, msg)
}

// info is Play's detail read: readInfo, then the forget of a torrent
// reported gone that do applies to every torrent path.
func (p *realDebrid) info(ctx context.Context, id string) (*rdInfo, error) {
	info, err := p.readInfo(ctx, id, nil)
	if errors.Is(err, ErrGone) && id != "" {
		p.list.forget(id)
	}
	return info, err
}

// readInfo is the detail request and decode Play's info and Keep share. It
// forgets nothing, so Keep's reads leave Play's list cache as it was.
// reply, when set, receives the answer.
func (p *realDebrid) readInfo(ctx context.Context, id string, reply *apiReply) (*rdInfo, error) {
	var info rdInfo
	if err := p.send(ctx, apiRequest{method: http.MethodGet, path: "/torrents/info/" + url.PathEscape(id), reply: reply}, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (p *realDebrid) CheckCached(context.Context, []string) (map[string]bool, error) {
	return nil, ErrUnsupported
}

type rdListItem struct {
	ID     string `json:"id"`
	Hash   string `json:"hash"`
	Status string `json:"status"`

	// Keep's reading only (keepListRows): a row that could not be read, which
	// keeps its place in the page, and one whose status could not. again is an
	// unread one whose item the page has named before.
	unread, odd, again bool
}

// once is the row, or one that names nothing if its page has named it before.
func (it rdListItem) once() rdListItem {
	if it.again {
		return rdListItem{}
	}
	return it
}

// ErrListIncomplete reports that an account's torrent list could not be
// read in full. It never means the list is empty: a caller must not treat a
// torrent as absent from an account it could not read.
var ErrListIncomplete = errors.New("debrid: torrent list could not be read in full")

// errListOpen is ErrListIncomplete for a listing whose every answer arrived
// whole and in its proper form, but which leaves something open: a row that
// cannot be read, a list longer than one reading takes, or one that moved
// between its pages. What it does show can be relied on.
var errListOpen error = listOpen{ErrListIncomplete}

type listOpen struct{ error }

func (e listOpen) Unwrap() error { return e.error }

// errListUnsettled is a read whose pages did not add up to one list.
var errListUnsettled = errors.New("real-debrid: torrent list changed or could not be counted while it was read")

// errRDRowUnread is a read of Keep's in which a row that joins two pages
// cannot be read.
var errRDRowUnread = fmt.Errorf("real-debrid: a row between two pages cannot be read: %w", errListOpen)

// rdListPage is the largest page Real-Debrid documents for GET /torrents.
const rdListPage = 5000

// A full read of Play's can spend four data pages plus one head verification. Bound
// decoded row count and decompressed response bytes independently.
const (
	rdListPageBytes = 4 << 20
	rdListMaxBytes  = 8 << 20
)

// keepListMaxRows is how many of an account's rows Keep reads, on every provider: more
// than twice what 20,000 kept titles are, and a bound for the memory they take.
const keepListMaxRows = 50_000

// rdListBounds is what one read of the list may take from the account, and what
// follows a page over its bytes: the first is asked for again with fewer
// rows, and the read ends there unless it goes on in that size, as it then does
// from any page.
type rdListBounds struct {
	rows, pages int
	page        int64 // bytes of one answer
	bytes       int64 // of all answers, the one that was too large included
	again       int
	on          bool
}

// Play needs an answer soon and the newest rows most. Keep needs the whole list,
// at up to 1,600 bytes a row: its pages are enough for all rows in the smaller size too.
var (
	rdPlayBounds = rdListBounds{rows: 16_000, pages: 4, page: rdListPageBytes, bytes: rdListMaxBytes, again: 100}
	rdKeepBounds = rdListBounds{rows: keepListMaxRows, pages: keepListMaxRows/(rdListPage/2-1) + 1, page: 16 << 20, bytes: 128 << 20, again: rdListPage / 2, on: true}
)

var errRDListBudget = errors.New("real-debrid: torrent list exceeded its read budget")

// errRDHeadUnread: the pages were read, and not whether they are one list.
var errRDHeadUnread = fmt.Errorf("%w: its newest row was not read again", errListUnsettled)

var errRDListCountMissing = fmt.Errorf("%w: missing X-Total-Count", errListUnsettled)

// IsListLookupDeferred reports that a bounded list read could not establish
// whether a torrent is held, so playback must defer any add on this account.
func IsListLookupDeferred(err error) bool {
	return errors.Is(err, errRDListBudget) || errors.Is(err, errListUnsettled)
}

// IsListBudgetStop reports that a Real-Debrid list read stopped at its read
// budget after validated pages: the rows read are the newest part of the
// list, and nothing older was read.
func IsListBudgetStop(err error) bool {
	return errors.Is(err, errRDListBudget)
}

// listAll reads the account's whole torrent list (newest first), one page
// at a time, each page through the account's pacer like any other call.
// Every page must report the same total in X-Total-Count. Each page after
// the first starts on the last row already read and must begin with it,
// and after the last page the first row is read again and must be the
// same with the same total, so the pages belong to one list. The ids read
// must be distinct and not blank, and as many as the total. A read that
// does not add up is not tried again in the same run, and nor is any other
// failure (transport, authentication, a rate limit, a pacer refusal); the
// error wraps ErrListIncomplete.
func (p *realDebrid) listAll(ctx context.Context) ([]rdListItem, error) {
	items, _, err := p.listPages(ctx, false, rdPlayBounds, p.listRows)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrListIncomplete, err)
	}
	return items, nil
}

// listPages returns a validated prefix with errRDListBudget if playback
// runs out of room. Full-list callers stop as soon as the count is over budget.
func (p *realDebrid) listPages(ctx context.Context, boundedLookup bool, bounds rdListBounds, read rdListRead) ([]rdListItem, int, error) {
	remaining := bounds.bytes
	limit := rdListPage
	next := func(offset int) ([]rdListItem, int, error) {
		page, total, err := p.listPage(ctx, offset, limit, bounds.page, &remaining, read)
		if boundedLookup && errors.Is(err, errRDListBudget) && limit > bounds.again && (offset == 0 || bounds.on) {
			// A page with unusually large rows can exceed the byte limit on
			// its own. Spend the remaining budget on a smaller one.
			limit = bounds.again
			page, total, err = p.listPage(ctx, offset, limit, bounds.page, &remaining, read)
		}
		return page, total, err
	}
	page, total, err := next(0)
	if err == nil && limit == bounds.again && !bounds.on && len(page) == limit && len(page) < total {
		if !validRDListIDs(page, make(map[string]bool, len(page))) {
			return nil, total, errListUnsettled
		}
		return page, total, errRDListBudget
	}
	if errors.Is(err, errRDListCountMissing) && len(page) == limit {
		// A response can supply clean rows without a count. Confirm an
		// oversized account with the small request before treating it as
		// a budget stop. Match the head so both reads refer to the same list.
		head, n, probeErr := p.listPage(ctx, 0, 1, bounds.page, &remaining, read)
		if probeErr != nil {
			return nil, total, probeErr
		}
		if n > bounds.rows && len(head) == 1 && sameListRow(head[0], page[0]) && validRDListIDs(page, make(map[string]bool, len(page))) {
			return page, n, errRDListBudget
		}
	}
	if err != nil {
		return nil, total, err
	}
	if total > bounds.rows && !boundedLookup {
		return nil, total, errRDListBudget
	}
	seen := make(map[string]bool, min(total, bounds.rows))
	if !validRDListIDs(page, seen) {
		return nil, total, errListUnsettled
	}
	out, pages := page, 1
	for len(page) == limit && len(out) < total {
		if pages == bounds.pages || (total > bounds.rows && len(out)+limit-1 > bounds.rows) {
			return out, total, errRDListBudget
		}
		var n int
		if page, n, err = next(len(out) - 1); err != nil {
			return out, total, err
		}
		if len(page) > 0 && (page[0].unread || out[len(out)-1].unread) {
			return out, total, errRDRowUnread // the pages cannot be joined
		}
		if n != total || len(page) == 0 || len(out)+len(page)-1 > total || !sameListRow(page[0], out[len(out)-1]) || !validRDListIDs(page[1:], seen) {
			return nil, total, errListUnsettled
		}
		out = append(out, page[1:]...)
		pages++
	}
	if len(out) != total {
		return nil, total, errListUnsettled
	}
	if pages > 1 {
		head, n, err := p.listPage(ctx, 0, 1, bounds.page, &remaining, read)
		if bounds.on && errors.Is(err, errRDListBudget) {
			err = errRDHeadUnread // Keep takes an end of its own for the list's
		}
		if err != nil {
			return out, total, err
		}
		if out[0].unread || len(head) == 1 && head[0].unread {
			return out, total, errRDRowUnread
		}
		if n != total || len(head) != 1 || !sameListRow(head[0], out[0]) {
			return nil, total, errListUnsettled
		}
	}
	return out, total, nil
}

// The page overlap is checked separately. Any other repeated or blank id
// means the rows do not make up one list.
func validRDListIDs(items []rdListItem, seen map[string]bool) bool {
	for _, it := range items {
		if it.unread {
			continue
		}
		if strings.TrimSpace(it.ID) == "" || seen[it.ID] {
			return false
		}
		seen[it.ID] = true
	}
	return true
}

// rdListRead reads one page of the account's list: Play's listRows, or
// Keep's keepListRows.
type rdListRead func(context.Context, apiRequest) ([]rdListItem, error)

func (p *realDebrid) listRows(ctx context.Context, r apiRequest) (page []rdListItem, err error) {
	err = p.do(ctx, r, &page)
	return page, err
}

// sameListRow reports whether a row read twice is the same torrent: the
// same id, hash and status. A status change can invalidate the badge.
func sameListRow(a, b rdListItem) bool {
	hash := func(h string) string {
		if n := normalizeBareHash(h); n != "" {
			return n
		}
		return strings.ToLower(strings.TrimSpace(h))
	}
	return !a.unread && !b.unread && a.ID == b.ID && a.Status == b.Status && hash(a.Hash) == hash(b.Hash)
}

// listPage reads rows and their reported account total. A 204 can only
// establish an empty account when the provider also reports a zero count.
func (p *realDebrid) listPage(ctx context.Context, offset, limit int, most int64, remaining *int64, read rdListRead) ([]rdListItem, int, error) {
	if *remaining <= 0 {
		return nil, 0, errRDListBudget
	}
	var reply apiReply
	query := url.Values{"limit": {strconv.Itoa(limit)}}
	if offset != 0 {
		query.Set("offset", strconv.Itoa(offset))
	}
	budget := min(*remaining, most)
	page, err := read(ctx, apiRequest{method: http.MethodGet, path: "/torrents", query: query, reply: &reply, maxResponseBytes: budget, statesEmpty: rdStatesEmpty})
	total, counted := rdTotalCount(reply.header)
	if err != nil {
		if errors.Is(err, errRDListBudget) {
			// The HTTP reader consumes one extra byte to detect overflow.
			*remaining -= budget + 1
			if reply.status != http.StatusOK {
				return nil, 0, statusError("real-debrid", reply.status, http.StatusText(reply.status))
			}
		}
		return nil, total, err
	}
	*remaining -= reply.size
	if p.listHasCredentialEcho(page) {
		return nil, 0, errProviderCredentialEcho
	}
	if len(page) > limit || (page == nil && reply.status != http.StatusNoContent) {
		return nil, total, fmt.Errorf("%w: response rows do not match the request (HTTP %d)", errListUnsettled, reply.status)
	}
	if !counted {
		if len(reply.header.Values("X-Total-Count")) == 0 {
			return page, 0, errRDListCountMissing
		}
		return nil, 0, fmt.Errorf("%w: invalid or conflicting X-Total-Count", errListUnsettled)
	}
	if len(page) > total || (reply.status == http.StatusNoContent && total != 0) {
		return nil, total, fmt.Errorf("%w: response rows do not match the request or count (HTTP %d)", errListUnsettled, reply.status)
	}
	return page, total, nil
}

// rdStatesEmpty reports a count of zero, which makes a 204 the whole list of
// an empty account.
func rdStatesEmpty(header http.Header) bool {
	total, counted := rdTotalCount(header)
	return counted && total == 0
}

// Repeated counts can arrive as separate fields or a comma-joined field.
// Accept them only when all values agree.
func rdTotalCount(header http.Header) (int, bool) {
	total := -1
	for _, field := range header.Values("X-Total-Count") {
		for value := range strings.SplitSeq(field, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || n < 0 || (total >= 0 && n != total) {
				return 0, false
			}
			total = n
		}
	}
	return max(total, 0), total >= 0
}

// Find checks the account for a held torrent. When a full read exceeds the
// budget, playback can use a miss from a bounded scan. Low-priority work
// that cannot add only uses positively known matches or complete lists.
func (p *realDebrid) Find(ctx context.Context, hash string) (string, error) {
	if yieldsToPlay(ctx) {
		id, err := p.list.known(p.opts.Now(), hash)
		if err == nil || !listReadAllowed(ctx, lane.SiteRDFind) {
			return id, err
		}
		if id, err = p.list.find(ctx, p.opts.Now, hash, p.loadRecent, p.loadAll); err != nil {
			return "", fmt.Errorf("%w: %w", errRDListUnknown, err)
		}
		return id, nil
	}
	lane.Shadow(lane.SiteRDFind, laneOf(ctx), lane.ListRead, lane.AddOnly, lane.Yes)
	return p.list.find(ctx, p.opts.Now, hash, p.loadRecent, p.loadAll)
}

// errRDGoneListed is a torrent reported gone that lists read since still
// name, with no other row of its hash: it may still be there, so nothing
// is added.
var errRDGoneListed = fmt.Errorf("real-debrid: torrent reported gone is still listed: %w", ErrGone)

// errRDHashChanged is an account torrent that now holds another hash.
var errRDHashChanged = errors.New("real-debrid: account torrent hash changed")

// findOther looks the hash up again after torrent stale turned out gone
// (cause), for another row of it, in lists read since. Low-priority work
// that may not add is undecided without reading. For low-priority work, a
// read the budget refused, a whole list that moved while read, or a wait
// the caller gave up is undecided; any other failure counts against the
// account, as the add it stands in for would. A torrent that now holds
// another hash does not count as listed.
func (p *realDebrid) findOther(ctx context.Context, hash, stale string, cause error) (string, error) {
	if !addAllowed(ctx, lane.SiteRDFindOther, lane.AddOnly) {
		return "", errRDListUnknown
	}
	id, listed, err := p.list.findOther(ctx, p.opts.Now, hash, stale, p.loadRecent, p.loadAll)
	switch {
	case err != nil && yieldsToPlay(ctx) && (errors.Is(err, core.ErrBudgetExhausted) || errors.Is(err, errListUnsettled) || errors.Is(err, errRDListBudget) || ctx.Err() != nil):
		return "", fmt.Errorf("%w: %w", errRDListUnknown, err)
	case err != nil:
		return "", err
	case id == "" && listed && !errors.Is(cause, errRDHashChanged):
		return "", errRDGoneListed
	}
	return id, nil
}

// keepSettled reads what became of an add of the hash that is remembered as
// unconfirmed, for a Keep add: an item to use or follow (keepProgress), or
// none. With none a new add may leave once the earlier one's send window
// has passed; an item that only waits for its selection never holds it.
func (p *realDebrid) keepSettled(ctx context.Context, key answerKey) (id string, settled bool, err error) {
	now := p.opts.Now()
	previous := p.pace.answer(ctx, key, now)
	if !previous.needsReconciliation() {
		return "", true, nil
	}
	p.pace.noteRemembered()
	id, err = keepProgress(ctx, p, key.hash)
	if errors.Is(err, errRDAddUnconfirmed) && !now.Before(previous.expires.Add(keepSendWindow-answerHoldTTL)) {
		err = nil
	}
	return id, true, err
}

// loadAll checks as much of the account as fits within the list budget.
func (p *realDebrid) loadAll(ctx context.Context) (rdList, error) {
	items, total, err := p.listPages(ctx, true, rdPlayBounds, p.listRows)
	if errors.Is(err, errRDListBudget) && len(items) > 0 {
		if core.KeepWork(ctx) {
			return rdList{}, errRDListUnknown
		}
		// Recent additions are the most likely duplicates. A match outside
		// this prefix may be added again, but a large account can still play.
		log := slog.Default()
		if d, ok := ctx.Value(diagnosticKey{}).(providerDiagnostic); ok {
			log = d.log
		}
		log.Info(message.NewPrinter(language.English).Sprintf(
			"Real-Debrid account has %d torrents. Checked the newest %d for existing downloads", total, len(items)))
		l := rdListOf(items)
		l.more = true
		return l, nil
	}
	if err != nil {
		return rdList{}, fmt.Errorf("%w: %w", ErrListIncomplete, err)
	}
	return rdListOf(items), nil
}

// loadRecent reads the account's 100 most recent torrents and notes whether
// the account holds more: by the reply's total, or when it has none, by a
// full page (rdMore).
func (p *realDebrid) loadRecent(ctx context.Context) (rdList, error) {
	var items []rdListItem
	var reply apiReply
	if err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents", query: url.Values{"limit": {"100"}}, reply: &reply}, &items); err != nil {
		return rdList{}, err
	}
	if p.listHasCredentialEcho(items) {
		return rdList{}, errProviderCredentialEcho
	}
	l := rdListOf(items)
	l.more = rdMore(items, reply)
	return l, nil
}

func (p *realDebrid) listHasCredentialEcho(items []rdListItem) bool {
	return slices.ContainsFunc(items, func(item rdListItem) bool { return providerCredentialEcho(p.key, item.ID) })
}

// rdMore reports whether an account holds more than the rows a recent page
// returned. A reported count different from the rows returned, a 200
// whose body is not an array, or a blank or repeated id means the page does
// not show the whole account.
func rdMore(items []rdListItem, reply apiReply) bool {
	more := len(items) >= 100
	if counts := reply.header.Values("X-Total-Count"); len(counts) > 0 {
		total, ok := rdTotalCount(reply.header)
		more = !ok || total != len(items)
	}
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.ID) == "" || seen[it.ID] {
			more = true
		}
		seen[it.ID] = true
	}
	if items == nil && reply.status != http.StatusNoContent {
		more = true
	}
	return more
}

// rdIndex maps each hash to a downloaded torrent, or else to one still on
// its way. Rows with a blank id are left out.
func rdIndex(items []rdListItem) map[string]string {
	m := map[string]string{}
	for _, it := range items {
		if it.Status == "downloaded" && strings.TrimSpace(it.ID) != "" && m[strings.ToLower(it.Hash)] == "" {
			m[strings.ToLower(it.Hash)] = it.ID
		}
	}
	for _, it := range items {
		switch it.Status {
		case "magnet_conversion", "waiting_files_selection", "queued", "downloading", "compressing", "uploading":
			if hash := strings.ToLower(it.Hash); strings.TrimSpace(it.ID) != "" && m[hash] == "" {
				m[hash] = it.ID
			}
		}
	}
	return m
}

// rdListOf indexes rows: the row to use for each hash, the one to use
// next, and the hash of every other row by id (failed rows and further
// copies), which says a torrent is still listed.
func rdListOf(items []rdListItem) rdList {
	l := rdList{byHash: rdIndex(items), downloaded: map[string]bool{}}
	var rest []rdListItem
	for _, it := range items {
		if it.Status == "downloaded" && strings.TrimSpace(it.ID) != "" {
			l.downloaded[it.ID] = true
		}
		if it.ID != l.byHash[strings.ToLower(it.Hash)] {
			rest = append(rest, it)
		}
	}
	l.second = rdIndex(rest)
	for _, it := range rest {
		if hash := strings.ToLower(it.Hash); strings.TrimSpace(it.ID) != "" && it.ID != l.second[hash] {
			if l.rest == nil {
				l.rest = map[string]string{}
			}
			l.rest[it.ID] = hash
		}
	}
	return l
}

var errRDAddBlockedRecorded = fmt.Errorf("real-debrid: recorded add decline: %w", ErrBlockedHash)

var errRDAddUnconfirmed = fmt.Errorf("real-debrid: torrent add could not be confirmed: %w", core.ErrSourceUnavailable)
var errRDAddPaused = fmt.Errorf("real-debrid: adds may be temporarily paused for this account: %w", ErrTransient)

// findUnconfirmed is reconcileAdd's read of the account for Play.
func (p *realDebrid) findUnconfirmed(ctx context.Context, hash string, since time.Time) (id string, err error) {
	var reply apiReply
	items, err := p.listRows(ctx, apiRequest{method: http.MethodGet, path: "/torrents", query: url.Values{"limit": {"100"}}, reply: &reply})
	if err != nil {
		return "", err
	}
	if p.listHasCredentialEcho(items) {
		return "", errProviderCredentialEcho
	}
	for _, it := range items {
		if strings.TrimSpace(it.ID) != "" && strings.EqualFold(it.Hash, hash) {
			return it.ID, nil
		}
	}
	if !since.IsZero() && rdMore(items, reply) && fullListRead(ctx, lane.SiteRDFindSince) {
		return p.list.findSince(ctx, p.opts.Now, hash, since, p.loadAll)
	}
	return "", nil
}

// reconcileAdd bypasses the list snapshot and considers pending torrents as
// well as downloaded ones; both can be the result of a committed POST. A
// later pass (since set, the time the add was left unconfirmed) also looks
// in a whole list read after since when the account holds more than the
// recent page; a whole list that cannot be read is an error.
func (p *realDebrid) reconcileAdd(ctx context.Context, hash string, since time.Time) (id string, err error) {
	id, err = p.findUnconfirmed(ctx, hash, since)
	return p.reconciled(ctx, hash, id, err)
}

// reconciled remembers the item an unconfirmed add ended on.
func (p *realDebrid) reconciled(ctx context.Context, hash, id string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if providerCredentialEcho(p.key, id) {
		return "", errProviderCredentialEcho
	}
	if id == "" {
		return "", errRDAddUnconfirmed
	}
	p.pace.mu.Lock()
	p.pace.api.ListHits++
	p.pace.mu.Unlock()
	p.pace.writeAnswer(ctx, answerKey{hash: hash}, learnedAnswer{verdict: answerPending, torrentID: id}, p.opts.Now())
	return id, nil
}

func rdFiles(info *rdInfo) []File {
	out := make([]File, 0, len(info.Files))
	for _, f := range info.Files {
		out = append(out, File{ID: strconv.Itoa(f.ID), Path: f.Path, Size: f.Bytes, selected: f.Selected == 1})
	}
	return out
}

// rdMediaClass returns the pack media class of p ("video", "audio", "book",
// or "comic"), or "" for sidecars, artwork, metadata, and generic archives.
func rdMediaClass(p string) string {
	if isVideo(p) {
		return "video"
	}
	switch fam := nzb.FileFamily(p); fam {
	case "audio", "book", "comic":
		return fam
	default:
		return ""
	}
}

// rdSelection lists the files to select: the chosen one and every other
// sibling file of the same media class in the torrent. Real-Debrid serves a
// torrent instantly only for a file set it already holds, and Torrentio, DMM
// and other debrid apps select every file of a pack, so a cached season pack
// (#262), album, ebook pack, or comic pack is held as the whole pack and
// asking for one file of it starts a new download.
func rdSelection(files []File, chosen File) string {
	ids := []string{chosen.ID}
	class := rdMediaClass(chosen.Path)
	if class == "" {
		return chosen.ID
	}
	for _, f := range files {
		if f.ID == chosen.ID || f.Size <= 0 {
			continue
		}
		if class == "video" {
			if isVideo(f.Path) && !isExtra(f.Path) {
				ids = append(ids, f.ID)
			}
		} else if rdMediaClass(f.Path) == class {
			ids = append(ids, f.ID)
		}
	}
	return strings.Join(ids, ",")
}

// linkFor maps a selected file to its hoster link: links[] holds one entry
// per selected file, in file order.
func rdLinkFor(info *rdInfo, fileID string) string {
	i := 0
	for _, f := range info.Files {
		if f.Selected != 1 {
			continue
		}
		if strconv.Itoa(f.ID) == fileID {
			if i < len(info.Links) {
				return info.Links[i]
			}
			return ""
		}
		i++
	}
	return ""
}

// rdUnconfirmedAnswer names why an add's id came from the account list.
func rdUnconfirmedAnswer(err error) string {
	switch {
	case err == nil:
		return "no id"
	case errors.Is(err, errDuplicateTorrent):
		return "duplicate"
	}
	return "transport"
}

func (p *realDebrid) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	req.provider = p
	ctx = context.WithValue(ctx, providerResponseCredentialKey{}, p.key)
	return p.pace.acquireRemembered(ctx, req, p.opts.Now, p.acquire)
}

func (p *realDebrid) acquire(ctx context.Context, req AcquireRequest) (_ *Acquired, err error) {
	ctx = withTrackerRedaction(ctx, req.Magnet)
	if req.Private && !req.privateChecked {
		var perr error
		req, perr = prepareAcquire(ctx, p, req, false)
		if perr != nil {
			return nil, perr
		}
	}
	id, added := req.TorrentID, false
	key := answerKey{hash: req.InfoHash}
	settled := false // Keep: an earlier unconfirmed add no longer holds this one
	if id == "" && keepTicketOf(ctx) != nil {
		if id, settled, err = p.keepSettled(ctx, key); err != nil {
			return nil, err
		}
	}
	if id == "" {
		now := p.opts.Now()
		if previous := p.pace.answer(ctx, key, now); previous.needsReconciliation() && !settled {
			p.pace.noteRemembered()
			if previous.verdict == answerReconcileWait {
				retryAfter := previous.retryAfter
				if retryAfter == 0 { // entries written before retry time was stored separately
					retryAfter = previous.expires.Add(-answerHoldTTL + listTTL).Unix()
				}
				if now.Unix() < retryAfter {
					return nil, errRDAddUnconfirmed
				}
			}
			previous.verdict = answerReconcileWait
			previous.retryAfter = now.Add(listTTL).Unix()
			p.pace.writeAnswer(ctx, key, previous, now)
			id, err = p.reconcileAdd(ctx, req.InfoHash, previous.expires.Add(-answerHoldTTL))
			if err != nil {
				return nil, err
			}
		} else if req.skipAdd {
			return nil, errAddNameSkipped
		} else {
			var out struct {
				ID string `json:"id"`
			}
			add := apiRequest{method: http.MethodPost, path: "/torrents/addMagnet", form: url.Values{"magnet": {req.Magnet}}}
			if len(req.torrentData) > 0 {
				add = apiRequest{method: http.MethodPut, path: "/torrents/addTorrent", body: bytes.NewReader(req.torrentData), ctype: "application/x-bittorrent"}
			}
			add.hash = req.InfoHash
			if t := keepTicketOf(ctx); t != nil {
				if err := p.pace.holdTrialRoom(t, keepRDAddReads); err != nil {
					return nil, err
				}
				defer p.pace.dropTrialRoom(t)
			}
			att := req.claims.begin()
			err := p.do(att.bind(ctx), add, &out)
			switch {
			case err == nil && providerCredentialEcho(p.key, out.ID):
				// The add may have committed but its receipt names no safe
				// item. Keep only the reconciliation marker.
				att.ack(claimAnswer{})
				at := p.opts.Now()
				p.pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerReconcile}, at)
				return nil, errProviderCredentialEcho
			case err == nil && out.ID != "":
				id, added = out.ID, true
				// A Real-Debrid add answered 201 made a new item: the id is
				// this add's own. Another success status proves nothing.
				ans := claimAnswer{itemID: id, itemKind: itemTorrent, origin: originCreated, proof: proofStrong}
				// Neither does an id that Keep has met on the account before.
				if status := att.answerStatus(); status != http.StatusCreated || keepSent(ctx) && p.pace.keepKnown().met(id) {
					ans.origin, ans.proof = originUnknown, proofNone
					ans.evidence = map[string]string{"status": strconv.Itoa(status)}
				}
				att.ack(ans)
			case err == nil, errors.Is(err, ErrTransport), errors.Is(err, errDuplicateTorrent):
				answer := rdUnconfirmedAnswer(err)
				unconfirmedAt := p.opts.Now()
				unconfirmed := learnedAnswer{verdict: answerReconcile, expires: unconfirmedAt.Add(answerHoldTTL)}
				kerr := keepUnnamed(ctx, err)
				if kerr == nil || errors.Is(kerr, errRDAddUnconfirmed) {
					// Only an unanswered Keep add is Play's to look for.
					p.pace.writeAnswer(ctx, key, unconfirmed, unconfirmedAt)
				}
				if kerr != nil {
					att.fail(err)
					return nil, kerr
				}
				if ctx.Err() != nil {
					return nil, errRDAddUnconfirmed
				}
				id, err = p.reconcileAdd(ctx, req.InfoHash, time.Time{})
				if err != nil {
					retry := p.opts.Now()
					unconfirmed.verdict = answerReconcileWait
					unconfirmed.retryAfter = retry.Add(listTTL).Unix()
					p.pace.writeAnswer(ctx, key, unconfirmed, retry)
					return nil, err
				}
				if id != "" {
					att.ack(claimAnswer{itemID: id, itemKind: itemTorrent, origin: originReconciled, proof: proofWeak,
						evidence: map[string]string{"answer": answer}})
				}
			default:
				keepAddRejected(ctx, err)
				att.fail(err)
				return nil, err
			}
		}
	}
	if providerCredentialEcho(p.key, id) {
		return nil, errProviderCredentialEcho
	}
	defer func() {
		if err == nil {
			p.list.remember(req.InfoHash, id)
		}
	}()
	removed := false
	trial, told := false, false // told: a poll says that it is not cached, and a moment passed
	cleanup := func(reason claimReason) bool {
		if trial && !told && reason == reasonUncachedTrial {
			trialMoment(ctx, p.opts.PollInterval)
		}
		removed = req.cleanupAdded(ctx, reason, added, id, p.Remove)
		return removed
	}
	ready := false
	defer func() {
		if added && !ready && acquireCancelled(ctx, err) {
			err = req.finishCancelledTrial(ctx, err, id, true, cleanup)
			return
		}
		if err != nil && added && !removed && pendingTorrent(err) == "" && !errors.Is(err, ErrBlockedHash) && !errors.Is(err, errItemEnded) {
			p.pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerPending, torrentID: id}, p.opts.Now())
		}
	}()
	acked := p.opts.Now()
	info, err := p.addedInfo(ctx, id, req.InfoHash)
	for polls := 0; err == nil && info.Status == "magnet_conversion" && polls < p.opts.ReadyPolls*2; polls++ {
		if err = sleep(ctx, p.opts.PollInterval); err == nil {
			info, err = p.addedInfo(ctx, id, req.InfoHash)
		}
	}
	if err != nil {
		if added && !errors.Is(err, context.Canceled) && !acquireCancelled(ctx, err) && !keepUndecided(ctx, err) {
			cleanup(reasonFailedTrial)
		}
		return nil, err
	}
	if info.Hash != "" && req.InfoHash != "" && !strings.EqualFold(info.Hash, req.InfoHash) {
		return nil, fmt.Errorf("%w: %w", errRDHashChanged, ErrGone)
	}
	if req.Private && !core.HasTorrentTrackers(req.Magnet) && info.Status != "downloaded" {
		return nil, core.ErrPrivateUncached
	}
	var chosen File
	var unread error
	switch info.Status {
	case "waiting_files_selection":
		// Whose item it is comes before what is in it.
		if keepLeftover(ctx, id) {
			return nil, errKeepLeftover
		}
		if keepTicketOf(ctx) != nil && (info.ID != id || !strings.EqualFold(info.Hash, req.InfoHash)) {
			// As ResumeKeepSelection asks.
			keepSelectionStopped(ctx, id, errKeepSelectOwner)
			return nil, errKeepSelectOwner
		}
		if chosen, err = req.Choose(rdFiles(info)); err != nil {
			undecided := keepUndecided(ctx, err)
			if undecided && !errors.Is(err, ErrFilesIncomplete) {
				return nil, err
			}
			keepSelectionStopped(ctx, id, keepChoiceRefused(rdFiles(info), err))
			if !undecided && !acquireCancelled(ctx, err) {
				cleanup(reasonFailedTrial)
			}
			return nil, err
		}
		selection := rdSelection(rdFiles(info), chosen)
		if keepTicketOf(ctx).wantsEveryFile() {
			selection = rdEveryFile(rdFiles(info))
		}
		selectFiles := func(ids string) error {
			var reply apiReply
			err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/torrents/selectFiles/" + url.PathEscape(id), form: url.Values{"files": {ids}}, reply: &reply}, nil)
			if keepSent(ctx) {
				err = keepGoneBy(p, &reply, err)
			}
			return err
		}
		// From the selection on a Keep add that may not download has only its end:
		// ready, or removed again.
		trial = added && req.CachedOnly && req.RemoveUncached && keepSent(ctx)
		if trial {
			req.claims.attemptFor(id).arm()
		}
		err = selectFiles(selection)
		if errors.Is(err, ErrBlockedFile) && selection != chosen.ID && !restoresAccount(ctx, nil) {
			// A denied pack selection cannot identify which sibling was
			// denied. Try only the requested file on the same account item.
			// A restore puts the item back, which one file of it is not.
			err = selectFiles(chosen.ID)
		}
		if err != nil {
			if errors.Is(err, errKeepPrivate) && keepTicketOf(ctx).trialRemoved() && cleanup(reasonUncachedTrial) {
				// Seen private after a cached-only add: its files are never
				// selected, and nothing of it is left on the account.
				return nil, fmt.Errorf("real-debrid: the item was removed: %w", errKeepPrivateSelect)
			}
			keepSelectionStopped(ctx, id, err)
			if !errors.Is(err, ErrBlockedFile) && !acquireCancelled(ctx, err) && !keepUndecided(ctx, err) {
				cleanup(reasonFailedTrial)
			}
			return nil, err
		}
		read := func(ctx context.Context) (*rdInfo, error) { return p.addedInfo(ctx, id, req.InfoHash) }
		poll := func() (*rdInfo, error) { return read(ctx) }
		if trial {
			polling, stop := trialPolling(ctx, acked, p.opts.Now())
			defer stop()
			poll = func() (*rdInfo, error) { return pollTrial(ctx, polling, p.opts.PollInterval, read) }
		}
		for polls := 0; polls < p.opts.ReadyPolls; polls++ {
			info, err = poll()
			if errors.Is(err, errTrialUnread) {
				unread, info = err, &rdInfo{Status: "not ready"}
				break
			}
			if err != nil {
				if !acquireCancelled(ctx, err) && !keepUndecided(ctx, err) {
					cleanup(reasonFailedTrial)
				}
				return nil, err
			}
			if info.Status != "magnet_conversion" && info.Status != "waiting_files_selection" && info.Status != "queued" {
				break
			}
			if err = sleep(ctx, p.opts.PollInterval); err != nil {
				return nil, err
			}
			told = true
		}
	}
	switch info.Status {
	case "downloaded":
		ready = true
	case "magnet_error", "error", "virus", "dead":
		logProviderResponse(ctx, p.key, http.StatusOK, info.Status, "torrent ended in "+info.Status)
		cleanup(reasonFailedTrial)
		return nil, keepEnded(ctx, fmt.Errorf("real-debrid: torrent %s: %w", info.Status, errItemEnded))
	default: // queued, downloading, compressing, uploading: not cached
		return nil, req.notReady(id, fmt.Errorf("real-debrid: torrent is %s: %w", info.Status, core.ErrNotCached), unread, cleanup)
	}
	if info.Hash != "" && req.InfoHash != "" && !strings.EqualFold(info.Hash, req.InfoHash) {
		return nil, fmt.Errorf("%w after selection: %w", errRDHashChanged, ErrGone)
	}
	if restoresAccount(ctx, nil) {
		// The item is wanted, not a file of it: its links do not matter.
		return &Acquired{TorrentID: id, File: chosen, Added: added}, nil
	}
	files := rdFiles(info)
	selectedCount := 0
	for _, f := range files {
		if f.selected {
			selectedCount++
		}
	}
	if selectedCount == 0 || selectedCount != len(info.Links) {
		if !added {
			p.pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerPending, torrentID: id}, p.opts.Now())
		}
		return nil, fmt.Errorf("real-debrid: invalid selected-file links: %w", ErrTransport)
	}
	current := answerFiles(files)
	if len(req.rememberedFiles) != 0 && !slices.Equal(req.rememberedFiles, current) {
		p.pace.writeAnswer(ctx, key, learnedAnswer{verdict: answerCached, torrentID: id, files: current}, p.opts.Now())
	}
	if chosen.ID == "" {
		if chosen, err = req.Choose(files); err != nil {
			return nil, err
		}
	}
	if req.selectedFiles != nil {
		req.selectedFiles(files)
	}
	// Check the file identity again after selection. A changed ID or size
	// must never send a link belonging to a different file.
	if !slices.ContainsFunc(files, func(f File) bool {
		return f.selected && f.ID == chosen.ID && f.Path == chosen.Path && f.Size == chosen.Size
	}) {
		return nil, errSelectionMismatch
	}
	chosen.Link = rdLinkFor(info, chosen.ID)
	if chosen.Link == "" {
		return nil, fmt.Errorf("real-debrid: missing selected-file link: %w", ErrTransport)
	}
	return &Acquired{TorrentID: id, File: chosen, Added: added}, nil
}

func (p *realDebrid) Link(ctx context.Context, h Handle) (DirectLink, error) {
	return p.pace.linkRemembered(ctx, h, p.opts.Now, p.link)
}

var errRDNoLink = fmt.Errorf("real-debrid: unrestrict returned no link: %w", ErrGone)

func (p *realDebrid) link(ctx context.Context, h Handle) (DirectLink, error) {
	link := h.Link
	if link == "" {
		if h.TorrentID == "" {
			return DirectLink{}, ErrGone
		}
		info, err := p.info(ctx, h.TorrentID)
		if err != nil {
			return DirectLink{}, err
		}
		if info.Status != "downloaded" {
			return DirectLink{}, fmt.Errorf("real-debrid: torrent is %s: %w", info.Status, ErrGone)
		}
		if link = rdLinkFor(info, h.FileID); link == "" {
			return DirectLink{}, ErrGone
		}
	}
	var out struct {
		Download string `json:"download"`
		Filesize int64  `json:"filesize"`
	}
	if err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/unrestrict/link", form: url.Values{"link": {link}}}, &out); err != nil {
		return DirectLink{}, err
	}
	if out.Download == "" {
		return DirectLink{}, errRDNoLink
	}
	return DirectLink{URL: out.Download, Size: out.Filesize, Expires: p.opts.Now().Add(realDebridLinkTTL)}, nil
}

func (p *realDebrid) Remove(ctx context.Context, torrentID string) (err error) {
	k := p.pace.keepKnown() // before the request: this account's
	if torrentID == "" {
		return nil
	}
	defer scrubProviderError(ctx, &err, p.key)
	var reply apiReply
	remove := apiRequest{method: http.MethodDelete, path: "/torrents/delete/" + url.PathEscape(torrentID), reply: &reply}
	_, err = pacedCall(ctx, p.pace, remove, false, func(ctx context.Context, remove apiRequest) (struct{}, error) {
		if look, ok := removalLookOf(ctx); ok {
			if err := p.lookBefore(ctx, remove, torrentID, look); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, p.request(ctx, remove, nil)
	})
	if err == nil && reply.status != http.StatusNoContent {
		return fmt.Errorf("real-debrid: removal not confirmed (HTTP %d): %w", reply.status, ErrTransport)
	}
	if err == nil || errors.Is(err, ErrGone) {
		p.list.forget(torrentID)
		k.forget(ObservedTorrent, torrentID, p.opts.Now())
	}
	return err
}

// lookBefore reads the exact item after removal pacing. It compares no date: each
// add makes an item with an id of its own here, so this one is given to nobody
// else.
func (p *realDebrid) lookBefore(ctx context.Context, remove apiRequest, id string, look removalLook) error {
	var body json.RawMessage
	read, err := p.pace.onAdmission(ctx, remove, rdInfoRequest(id, nil))
	if err == nil {
		err = p.request(ctx, read, &body)
	}
	if err != nil {
		return look.unread(err)
	}
	r, err := rdInfoRow(body, id)
	if err != nil {
		return errRemovalKept
	}
	return look.stops(r.Row.Hash, "", r.State != ObservedFinished && r.State != ObservedUnknown)
}

func (p *realDebrid) Account(ctx context.Context) (Account, error) {
	if !core.KeepWork(ctx) {
		ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeTest)
	}
	var out struct {
		Username   string `json:"username"`
		Type       string `json:"type"`
		Expiration string `json:"expiration"`
	}
	if err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/user"}, &out); err != nil {
		return Account{}, err
	}
	a := Account{User: out.Username, Premium: out.Type == "premium"}
	a.Expires, _ = time.Parse(time.RFC3339, out.Expiration)
	return a, nil
}

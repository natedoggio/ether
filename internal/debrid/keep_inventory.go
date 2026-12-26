package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// KeepInventory is positive evidence only. Even an incomplete list can
// supply a match. An error prevents treating a miss as permission to add.
type KeepInventory struct {
	// Refresh takes this account's view again, on the original provider entry,
	// and reads first what of it is due.
	Refresh func(context.Context) KeepInventory
	// Due: the account, or its newest page, is to be read (Refresh) before a
	// torrent that is not among Items may count as not there.
	Due bool
	// Left: the account could not be read for a while (Err), so no title waits
	// for it any more. NoAdds: none ever does, since Keep gets nothing new there.
	Left, NoAdds            bool
	Kind                    string
	ProviderID, Fingerprint string
	// CredentialFP is the account's credential fingerprint, as a Keep
	// add's receipt names it (not Keep's user fingerprint).
	CredentialFP string
	Items        map[string][]KeepItem
	// Uncertain are the hashes with an item nobody can ask for: that release
	// is neither held nor absent. Err is about the account.
	Uncertain map[string]bool
	Err       error
	// Current: the entry is there, and no other user was named behind its key since.
	Current func() bool
	// State asks the provider for one item (hash, id; a queued one as
	// "queued:<id>"), listed or not. An item that is there and names another
	// hash is not the one asked for.
	State func(ctx context.Context, hash, id string) KeepLookup
	// Files are those of a finished item; ErrGone is one that has ended since.
	Files func(context.Context, string, string) ([]KeepFile, error)
	// Cached is of an account without items alone: which torrents its service has cached,
	// as it said within the last minutes (keepSaidLife). It is asked for the first one if
	// nobody did, and in the same question for as many of the others as it takes. One without
	// an answer is not in the map. Items is empty there, and the item of a cached torrent is
	// core.ServedItem. Nothing is ever added there.
	Cached func(ctx context.Context, hashes []string) (map[string]bool, error)
	// Past is there with it.
	Past *KeepPast
}

// KeepItem is a listed item in its state: finished, in transfer, or waiting
// for its file selection. What a state means for a title is the reader's
// question. A failed item is never listed. One in a state Ether does not know
// (ObservedUnknown) is to be asked for (KeepInventory.State).
type KeepItem struct {
	ID    string
	State ObservedState
}

// KeepFile deliberately omits provider links and transient file IDs.
type KeepFile struct {
	Path     string
	Size     int64
	Selected bool
}

// keepMostAccounts is how many accounts with a list Keep goes by, and how many without.
const keepMostAccounts = 16

// keepAccounts are the accounts that Keep goes by, in priority order: those with a library
// listing, and those that serve without one. The ones over a bound are left out as if they
// were not configured: nothing is looked for there, nobody waits for them, and no room there
// counts. What Keep has there already is still read, and played.
func (s *Service) keepAccounts() []*entry {
	var listed, served int
	return slices.DeleteFunc(s.active(), func(e *entry) bool {
		cfg, n := e.config(), &listed
		if keepServerOf(e.p) != nil {
			n = &served
		} else if !keepPolicies[cfg.Kind].lists {
			return true
		}
		if *n++; *n <= keepMostAccounts {
			return false
		}
		if _, told := s.keepOver.LoadOrStore(cfg.ID, true); !told {
			s.log.Warn("keep finds nothing on this account: there are too many", "provider", cfg.ID, "most", keepMostAccounts)
		}
		return true
	})
}

// KeepInventories takes the matcher's view of each account that Keep goes by, in priority
// order, as Ether knows it: no request leaves for it, and Due says what is to be read
// (keepInventory). Match hashes before requesting details. Hot reload replaces an entry on
// identity edits.
func (s *Service) KeepInventories(ctx context.Context) []KeepInventory {
	var out []KeepInventory
	for _, e := range s.keepAccounts() {
		if ctx.Err() != nil {
			return append(out, KeepInventory{Err: ErrListIncomplete})
		}
		out = append(out, s.keepInventory(ctx, e, e.config(), false))
	}
	return out
}

type keepCloudRow struct {
	displayFields
	RequestID, Status, OriginalLink string
}

// A detail read must still be held by the same rule as the listing.
// Only known activity can keep a match pending.
func classifyKeepRow(row any) ObservedState {
	switch r := row.(type) {
	case keepRDInfo:
		return classifyKeepRow(r.rdListItem)
	case rdListItem:
		if r.odd {
			return ObservedUnknown
		}
		switch r.Status {
		case "downloaded":
			return ObservedFinished
		case "waiting_files_selection":
			return ObservedAwaitSelection
		case "magnet_conversion", "queued", "downloading", "compressing", "uploading":
			return ObservedTransfer
		case "error", "magnet_error", "virus", "dead":
			return ObservedFailed
		}
	case adListed:
		if r.StatusCode == nil || *r.StatusCode < 0 {
			return ObservedUnknown
		}
		if *r.StatusCode == adStatusReady {
			return ObservedFinished
		}
		if *r.StatusCode < adStatusReady {
			return ObservedTransfer
		}
		if *r.StatusCode == adStatusTooLarge {
			return ObservedTooLarge
		}
		// 5-15 are AllDebrid's documented errors; a later code is Unknown.
		if *r.StatusCode <= adStatusLastError {
			return ObservedFailed
		}
	case keepTBTorrent:
		return keepTorBoxState(r.tbTorrent)
	case tbQueued:
		return ObservedTransfer
	case keepDLRow:
		return keepDLState(r.SrvMaint, r.Status, r.DownloadPercent)
	case keepCloudRow:
		switch strings.ToLower(r.Status) {
		case "downloaded":
			return ObservedFinished
		case "created", "queued", "downloading", "stalled": // no end is documented for a stall
			return ObservedTransfer
		case "error", "failed", "canceled", "cancelled":
			return ObservedFailed
		}
	case keepTorrinRow:
		return classifyKeepRow(r.torrinJob)
	case torrinJob:
		if r.ready() {
			return ObservedFinished
		}
		switch r.Status {
		case "pending", "queued", "downloading", "processing", "publishing":
			return ObservedTransfer
		case "failed", "evicted":
			return ObservedFailed
		}
	}
	return ObservedUnknown
}

// KeepPhase is what an unfinished item does, in Ether's own words.
type KeepPhase uint8

const (
	KeepPhaseUnknown  KeepPhase = iota
	KeepPhaseWaits              // for its turn, its metadata or its owner
	KeepPhaseTransfer           // it has its turn, with or without peers
)

// keepPhase is the phase of a row that classifyKeepRow calls in transfer.
func keepPhase(row any) KeepPhase {
	word := ""
	switch r := row.(type) {
	case rdListItem:
		word = r.Status
	case adListed:
		if r.StatusCode == nil {
			return KeepPhaseUnknown
		}
		if *r.StatusCode == 0 {
			return KeepPhaseWaits
		}
		return KeepPhaseTransfer
	case keepTBTorrent:
		word = r.DownloadState
	case tbQueued:
		return KeepPhaseWaits
	case keepCloudRow:
		word = r.Status
	case keepTorrinRow:
		word = r.Status
	case torrinJob:
		word = r.Status
	default: // Debrid-Link's numbers are not documented
		return KeepPhaseUnknown
	}
	word = strings.ToLower(strings.TrimSpace(word))
	for _, p := range []string{"queued", "checking", "paused", "magnet_conversion", "metadl", "created", "pending"} {
		if strings.HasPrefix(word, p) {
			return KeepPhaseWaits
		}
	}
	if word == "" {
		return KeepPhaseUnknown
	}
	return KeepPhaseTransfer
}

type keepRowKey struct {
	kind ItemKind
	id   string
}

// list reads p's library into o.Rows (rules on Observation and below) and says
// in o.reach how far it got.
func (o *Observation) list(ctx context.Context, p Provider) error {
	form := keepForm{p: p}
	err := o.walk(ctx, p, &form)
	rest, torn := form.done()
	if o.reach.page == nil {
		o.reach.page = rest
	}
	// Real-Debrid's reader cuts answers itself, and walk judges each page.
	_, rd := p.(*realDebrid)
	o.reach.ended = o.reach.ended && torn == nil && (rd || keepWholeOf(ctx).complete())
	o.Rows = slices.DeleteFunc(o.Rows, func(r ObservedItem) bool { return r.Kind == 0 })
	return err
}

// keepListRows reads a page of the account's list for Keep. A row it cannot
// read keeps its place, so the pages still add up.
func (p *realDebrid) keepListRows(ctx context.Context, r apiRequest) ([]rdListItem, error) {
	page, _, err := p.keepListPage(ctx, r)
	return page, err
}

// keepListPage is keepListRows with the answer they were read from.
func (p *realDebrid) keepListPage(ctx context.Context, r apiRequest) (_ []rdListItem, body json.RawMessage, err error) {
	r.strict = true
	if err = p.do(ctx, r, &body); err != nil {
		return nil, nil, err
	}
	rows, _ := keepListedRows(body, func(r *rdListItem) bool { return r.ID+r.Hash != "" })
	if rows == nil && len(body) != 0 { // a 204 has no body
		return nil, nil, ErrListIncomplete
	}
	page := make([]rdListItem, len(rows))
	for i, l := range rows {
		page[i] = l.Row
		page[i].unread = strings.TrimSpace(l.Row.ID) == "" || l.Row.Hash == ""
		page[i].odd = l.State == ObservedUnknown
	}
	if slices.ContainsFunc(page, func(it rdListItem) bool {
		return providerCredentialEcho(p.key, it.ID) || providerCredentialEcho(p.key, it.Hash)
	}) {
		return nil, nil, errProviderCredentialEcho
	}
	if !keepRDForm(r, page) {
		return nil, nil, fmt.Errorf("%w: a page contradicts itself", errListUnsettled)
	}
	if details, ok := ctx.Value(displayKey{}).(map[string]ObservedDisplay); ok {
		displays := displayRows(body)
		for i, r := range page {
			details[r.ID] = displayAt(displays, i)
		}
	}
	return page, body, nil
}

func (o *Observation) walk(ctx context.Context, p Provider, form *keepForm) error {
	seen := map[keepRowKey]int{} // index+1 in o.Rows
	var partial error
	_, isOffcloud := p.(*offcloud)
	// saw is given every row of every page as it was read, before a pager drops
	// or replaces one. Every id is remembered with what its first row says,
	// whatever is wrong with the rest of the row or whether it is a torrent of
	// ours.
	said := map[keepRowKey]ObservedItem{}
	saw := func(kind ItemKind, hash, id string, state ObservedState) {
		key, row := keepRowKey{kind, id}, ObservedItem{kind, id, strings.ToLower(hash), state}
		if first, again := said[key]; !again {
			said[key] = row
		} else if first != row {
			if o.contradicted == nil {
				o.contradicted = map[keepRowKey]bool{}
			}
			o.contradicted[key] = true
		}
	}
	// takes is given the rows the pages add up to: no id comes twice in them.
	taken := map[keepRowKey]bool{}
	takes := func(kind ItemKind, hash, id string, state ObservedState) {
		saw(kind, hash, id, state)
		key := keepRowKey{kind, id}
		if taken[key] {
			partial = worseListErr(partial, errListOpen)
		}
		taken[key] = true
	}
	add := func(kind ItemKind, hash, id string, state ObservedState, display ObservedDisplay) {
		takes(kind, hash, id, state)
		form.add(kind, id, hash, state)
		it, ok := keepRowOf(p, kind, id, hash, state)
		switch {
		case !ok:
			partial = worseListErr(partial, errListOpen)
			return
		case it.Kind == 0:
			o.omitted = true
			return
		}
		key := it.known()
		hash = it.Hash
		usableState := func(s ObservedState) bool { return !s.Failed() && s != ObservedUnknown }
		i := seen[key]
		if i == 0 && len(seen) >= keepListMaxRows {
			// The row bound counts distinct ids: an id already read never
			// meets it.
			partial = worseListErr(partial, errListOpen)
			o.reach.limits(kind)
			return
		}
		if i > 0 {
			// An id seen twice leaves the reading incomplete. A failed or
			// unknown row never took an id from the matcher before, so a
			// usable row after one replaces it, in its own place.
			prev := &o.Rows[i-1]
			if prev.Kind == 0 {
				return // this id already named conflicting hashes
			}
			if (kind == ObservedQueue || isOffcloud) && prev.Hash != hash {
				delete(o.Display, *prev)
				prev.Kind = 0
				return
			}
			if usableState(prev.State) || !usableState(state) {
				return
			}
			delete(o.Display, *prev)
			prev.Kind = 0 // dropped by list
		}
		o.Rows = append(o.Rows, it)
		if o.Display == nil {
			o.Display = make(map[ObservedItem]ObservedDisplay)
		}
		if state != ObservedFinished {
			display.Selected = nil
		}
		o.Display[it] = display
		seen[key] = len(o.Rows)
	}
	get := apiRequest{method: http.MethodGet, strict: true}
	switch p := p.(type) {
	case *realDebrid:
		part, details := false, make(map[string]ObservedDisplay)
		rows, _, err := p.listPages(context.WithValue(ctx, displayKey{}, details), true, rdKeepBounds, func(ctx context.Context, r apiRequest) ([]rdListItem, error) {
			ctx, whole := withKeepWhole(ctx)
			page, err := p.keepListRows(ctx, r)
			part = part || err == nil && !whole.complete() // not one that is read again in smaller pages
			for _, r := range page {
				saw(ObservedTorrent, r.Hash, r.ID, classifyKeepRow(r))
			}
			return page, err
		})
		for i, r := range rows {
			if i == keepPageRows { // the newest page, as an add reads it
				o.reach.page, _ = form.done()
			}
			r = r.once()
			add(ObservedTorrent, r.Hash, r.ID, classifyKeepRow(r), details[r.ID]) // one it could not read has neither
		}
		// Ether's own limit ends a reading too, once a page was read.
		o.reach.ended = !part && (err == nil || IsListBudgetStop(err) && len(rows) > 0)
		if err != nil && o.reach.ended {
			o.reach.limits(ObservedTorrent)
		}
		if IsListBudgetStop(err) && (partial != nil || len(rows) == 0) {
			// A skipped row, or no validated page: not a clean newest-first prefix.
			return errListOpen
		}
		if err != nil {
			return err
		}
	case *allDebrid:
		get.path = "/v4.1/magnet/status"
		raw, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		rows, one, err := keepADRows(raw)
		var wrap struct{ Magnets json.RawMessage }
		_ = json.Unmarshal(raw, &wrap)
		displays := displayRows(wrap.Magnets)
		for i, r := range rows {
			id := r.Row.ID.String()
			if !reKeepNumericID.MatchString(id) {
				id = "" // not an exact id: the row cannot be identified
			}
			add(ObservedTorrent, r.Row.Hash, id, r.State, displayAt(displays, i))
		}
		o.reach.ended = rows != nil && !one
		if one {
			return ErrListIncomplete // one magnet, not the list
		}
		if err != nil {
			return err
		}
		if len(rows) > adListAlone {
			o.Absence, o.byID = false, true
		}
	case *torBox:
		// The queue is read before the list, so an item promoted from one to
		// the other between the reads is in at least one. Its rows are
		// admitted after the list's, so the order and the row bound are the
		// list's first. A queued transfer exists only in getqueued; its id
		// is a namespace of its own. A real error on either read ends the
		// listing so its retry time survives. A full queue page keeps its
		// rows but is not the whole queue: QueueRead stays false.
		details := make(map[keepRowKey]ObservedDisplay)
		ctx = context.WithValue(ctx, displayKey{}, details)
		queued, list, queueErr := p.keepQueue(ctx, get)
		if queueErr != nil && !errors.Is(queueErr, ErrListIncomplete) {
			return queueErr
		}
		rows, shown, ended, err := p.keepTorrents(ctx)
		for _, r := range shown {
			saw(ObservedTorrent, r.Row.Hash, keepTBID(r.Row.ID), r.State)
		}
		for _, r := range rows {
			id := keepTBID(r.Row.ID)
			add(ObservedTorrent, r.Row.Hash, id, r.State, details[keepRowKey{ObservedTorrent, id}])
		}
		o.reach.ended = ended && list // what is no list says nothing of the entries
		if len(queued) >= keepQueueLimit {
			o.reach.limits(ObservedQueue)
		}
		listed := partial
		partial = queueErr // alone for a moment, for QueueRead
		for _, q := range queued {
			if !keepQueuedTorrent(&q.Row) {
				o.omitted = true
				continue
			}
			id := keepTBID(q.Row.ID)
			add(ObservedQueue, q.Row.Hash, id, q.State, details[keepRowKey{ObservedQueue, id}])
		}
		o.QueueRead = partial == nil
		if err != nil && !errors.Is(err, ErrListIncomplete) {
			return err
		}
		partial = worseListErr(worseListErr(partial, listed), err)
	case *debridLink:
		get.path = "/seedbox/list"
		get.query = url.Values{"perPage": {"100"}}
		data, err := p.do(ctx, get)
		if err != nil {
			return err
		}
		rows, err := keepListedRows(data, func(r *keepDLRow) bool { return r.ID != "" })
		for _, r := range rows {
			d := r.Row.display()
			if !r.Row.IsZip && r.State == ObservedFinished {
				if files, err := keepRows(r.Row.Files, func(f *keepDLFile) bool { return f.Name != "" }); err == nil {
					d.Selected = displayFiles(files, func(f keepDLFile) (string, int64) { return f.Name, f.Size })
				}
			}
			add(ObservedTorrent, r.Row.HashString, r.Row.ID, r.State, d)
		}
		o.reach.ended = rows != nil
		if len(rows) >= 100 {
			o.reach.limits(ObservedTorrent)
			return errListOpen
		}
		if err != nil {
			return err
		}
	case *offcloud:
		rows, err := p.keepHistory(ctx, get)
		o.reach.ended = rows != nil
		for _, r := range rows {
			hash, skip := keepCloudHash(r.Row.OriginalLink)
			if skip {
				o.omitted = true
				takes(ObservedTorrent, r.Row.OriginalLink, r.Row.RequestID, r.State)
				continue
			}
			add(ObservedTorrent, hash, r.Row.RequestID, r.State, r.Row.display())
		}
		if err != nil {
			return err
		}
		o.byID = true
	case *torrin:
		get.path = torrinJobsPath
		get.query = url.Values{"limit": {"50"}}
		// Newest first, keyset by (created_at, id). The walk ends only on a
		// short page that kept to the cursor: after the first page every row,
		// read or skipped, must have a time not after the cursor's and must
		// not be the cursor's own row (equal times move on by id). A null
		// page, a page that breaks this and the page budget leave the
		// reading incomplete: never the list's end.
		var before time.Time
		for page := 0; page < 16; page++ {
			var raw json.RawMessage
			if _, err := p.do(ctx, get, &raw); err != nil {
				return err
			}
			rows, err := keepListedRows(raw, func(j *keepTorrinRow) bool { return j.ID != "" })
			if rows == nil {
				return err
			}
			kept := true
			displays := displayRows(raw)
			for i, l := range rows {
				r, created := l.Row, l.Row.created()
				d := displayAt(displays, i)
				d.Added = created
				d.Selected = displayFiles(r.Streams, func(f torrinStream) (string, int64) { return f.Name, f.Size })
				add(ObservedTorrent, r.InfoHash, r.ID, l.State, d)
				if page > 0 && (created.IsZero() || created.After(before) || r.ID == get.query.Get("before_id")) {
					kept = false
				}
			}
			if !kept {
				return errKeepListChanged
			}
			if len(rows) < 50 {
				o.reach.ended = true
				return partial
			}
			last := rows[len(rows)-1].Row
			if before = last.created(); before.IsZero() || last.ID == "" { // no page can follow a row it cannot read
				return errListOpen
			}
			get.query.Set("before", before.Format(time.RFC3339Nano))
			get.query.Set("before_id", last.ID)
		}
		o.reach.ended = true
		o.reach.limits(ObservedTorrent)
		return errListOpen
	default:
		return ErrUnsupported
	}
	return partial
}

// keepTorrinRow is a Torrin job in a listing. A time that cannot be read ends
// the paging and hides nothing else of the row.
type keepTorrinRow struct {
	torrinJob
	CreatedAt json.RawMessage `json:"created_at"`
}

func (r keepTorrinRow) created() (at time.Time) {
	if json.Unmarshal(r.CreatedAt, &at) != nil {
		return time.Time{}
	}
	return at
}

// worseListErr joins what the parts of a listing leave wrong: nothing that
// comes later makes a bad answer better. Something open is less than an
// answer that is not in its proper form.
func worseListErr(a, b error) error {
	if a == nil || errors.Is(a, errListOpen) && b != nil {
		return b
	}
	return a
}

// keepAddressable reports an id the provider's own detail read can
// address: never blank or longer than 256 bytes; not "." or ".." where it is a path segment
// (Real-Debrid, Offcloud, Torrin); no comma in Debrid-Link's ids= list,
// where an id it does not know returns the whole account. AllDebrid and
// TorBox ids are checked as exact integers before they get here.
func keepAddressable(p Provider, id string) bool {
	if strings.TrimSpace(id) == "" || len(id) > 256 {
		return false
	}
	switch p.(type) {
	case *torrin:
		return torrinJobPath(id) != ""
	case *realDebrid, *offcloud:
		return strings.TrimSpace(id) != "." && strings.TrimSpace(id) != ".."
	case *debridLink:
		return !strings.Contains(id, ",")
	}
	return true
}

// keepFiles is the one read of an item's files for Keep: the whole list, or
// an error. A caller picks a file by its place among the others, so a list
// with a part missing could name the wrong one, or say a file is not there
// that is. A file the item lists without a link is in it, not selected. An item
// whose files Keep can never use is errKeepNoFile.
func keepFiles(ctx context.Context, p Provider, hash, id string) ([]KeepFile, error) {
	files, err := keepWholeFiles(ctx, p, hash, id)
	if err != nil {
		return nil, err
	}
	return keepRecorded(p, files)
}

// keepRecorded are the files as Keep records them.
func keepRecorded(p Provider, files []File) ([]KeepFile, error) {
	if len(files) > keepListMax {
		return nil, errKeepNoFile
	}
	_, torbox := p.(*torBox)
	out := make([]KeepFile, 0, len(files))
	for _, f := range files {
		path, ok := keepListPath(f.Path)
		if !ok {
			return nil, errKeepNoFile // as keepList says at the add
		}
		if torbox && !f.selected {
			// An archive. Keep binds no file out of one, and its chooser takes
			// none without a size.
			f.Size = 0
		}
		out = append(out, KeepFile{path, f.Size, f.selected})
	}
	return out, nil
}

// keepWholeFiles is keepFiles' read: the files as the provider names them.
func keepWholeFiles(ctx context.Context, p Provider, hash, id string) ([]File, error) {
	ctx, whole := withKeepWhole(ctx)
	files, err := keepFileList(ctx, p, hash, id)
	if IsKeepUnnamed(err) {
		err = ErrFilesIncomplete
	}
	if (err == nil || errors.Is(err, ErrFilesIncomplete)) && !whole.complete() {
		return nil, ErrListIncomplete
	}
	if err != nil {
		return nil, err
	}
	if keepUnlisted(files) {
		return nil, ErrFilesIncomplete
	}
	return files, nil
}

// KeepCopyFact is what the read of an item says about one bound file.
type KeepCopyFact uint8

const (
	KeepCopyUnknown KeepCopyFact = iota // the answer leaves it open
	KeepCopyHas                         // the item has exactly this file
	KeepCopyLacks                       // a kept Play could not open it there
)

// keepCopyFacts reads a finished item that may be another copy of a kept
// torrent and answers for each bound file. An error answers for none. A file
// nobody is bound to decides nothing, whatever is odd about it.
func keepCopyFacts(ctx context.Context, p Provider, hash, id string, bound []KeepFile) ([]KeepCopyFact, error) {
	ctx, whole := withKeepWhole(ctx)
	files, err := keepFileList(ctx, p, hash, id)
	unusable := errors.Is(err, errKeepUnusable)
	if err != nil && !unusable {
		return nil, err
	}
	if !whole.complete() || !unusable && len(files) == 0 {
		return nil, ErrListIncomplete
	}
	out := make([]KeepCopyFact, len(bound))
	if _, ok := p.(*torBox); ok && slices.ContainsFunc(files, func(f File) bool { return f.ID == "" }) {
		return out, nil // Play takes no file of a list with an id it cannot ask by
	}
	for i, f := range bound {
		if out[i] = KeepCopyLacks; !unusable {
			out[i] = keepCopyFact(files, f)
		}
	}
	return out, nil
}

// keepCopyFact judges one bound file on an item's whole list by the match a
// kept Play makes (heldFile). A path the list has twice, in any letter case,
// a size it does not say and an id it gives to two files leave it open.
func keepCopyFact(files []File, bound KeepFile) KeepCopyFact {
	if bound.Path == "" || bound.Size <= 0 {
		return KeepCopyLacks // no file at all
	}
	if at, err := heldFile(files, bound.Path, bound.Size); err == nil && files[at].selected {
		return KeepCopyHas
	} else if err == nil {
		return KeepCopyLacks // left out of the item, or packed
	}
	at := -1
	for i, f := range files {
		if !strings.EqualFold(keepPath(f.Path), bound.Path) {
			continue
		}
		if at >= 0 || keepPath(f.Path) != bound.Path {
			return KeepCopyUnknown
		}
		at = i
	}
	switch {
	case at < 0:
		return KeepCopyLacks
	case files[at].Size <= 0:
		return KeepCopyUnknown
	case files[at].Size != bound.Size, files[at].ID == "" && !files[at].selected:
		return KeepCopyLacks // another file, or one without a link
	}
	return KeepCopyUnknown
}

// keepFileList is the files of the finished item id as the provider lists
// them. A file is selected when the item has it and a link to it can be
// asked for.
func keepFileList(ctx context.Context, p Provider, hash, id string) (files []File, err error) {
	finished := false // the answer names the item so
	defer func() {
		if finished {
			err = keepNotListed(err)
		}
	}()
	switch p := p.(type) {
	case *realDebrid:
		r, readErr := p.keepInfo(ctx, id, nil)
		if readErr != nil {
			return nil, readErr
		}
		if err := keepFinished(r.Row.Hash, hash, r.State); err != nil {
			return nil, err
		}
		finished = true
		files, err = keepRDFiles(r.Row.Files, r.Row.Links)
	case *allDebrid:
		r, statusErr := p.keepMagnet(ctx, id, nil)
		if statusErr != nil {
			return nil, statusErr
		}
		if err := keepFinished(r.Row.Hash, hash, r.State); err != nil {
			return nil, err
		}
		finished = true
		files, err = p.keepMagnetFiles(ctx, id, hash, nil)
	case *offcloud:
		status, statusErr := p.keepStatus(ctx, id, nil)
		if statusErr != nil {
			return nil, statusErr
		}
		if classifyKeepRow(keepCloudRow{Status: status}) != ObservedFinished {
			return nil, ErrListIncomplete
		}
		finished = true
		files, err = p.keepExplore(ctx, id, nil)
	case *torBox:
		r, err := p.keepTorrent(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		if err := keepFinished(r.Row.Hash, hash, r.State); err != nil {
			return nil, err
		}
		finished = true
		rows, err := keepTBFiles(r.Row.Files)
		if err != nil {
			return nil, err
		}
		for _, f := range rows {
			fid := f.ID.String()
			if !reHeldFileID.MatchString(fid) {
				fid = "" // no id a link can be asked by (openHeldFile)
			}
			files = append(files, File{ID: fid, Path: f.Name, Size: f.Size, selected: !f.Zipped}) // Keep binds no archive
		}
	case *debridLink:
		r, err := p.keepTorrent(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := keepFinished(r.Row.HashString, hash, r.State); err != nil {
			return nil, err
		}
		if finished = true; r.Row.IsZip {
			return nil, ErrFilesIncomplete
		}
		rows, err := keepFileRows(r.Row.Files, func(f *keepDLFile) string { return f.Name })
		if err != nil {
			return nil, err
		}
		for _, f := range rows {
			files = append(files, File{ID: f.ID, Path: f.Name, Size: f.Size, Link: f.DownloadURL, selected: true})
		}
	case *torrin:
		var reply apiReply
		r, readErr := p.keepJob(ctx, id, &reply)
		if readErr != nil {
			return nil, readErr
		}
		if err := keepFinished(r.Row.InfoHash, hash, r.State); err != nil {
			return nil, err
		}
		finished = true
		files, err = keepTorrinFiles(reply.body)
	default:
		return nil, ErrUnsupported
	}
	return files, err
}

// keepNames reports that a whole answer about an item names it: it gives the
// info hash of its torrent. One that does not decides nothing about the item, for
// the lookup and for the reader of its files alike (errKeepLookupAnswer).
func keepNames(hash string) bool { return reInfoHash.MatchString(strings.ToLower(hash)) }

// keepFinished reports, as nil, that a whole answer names the item of hash want
// as finished.
func keepFinished(hash, want string, state ObservedState) error {
	switch {
	case !keepNames(hash):
		return errKeepLookupAnswer
	case !strings.EqualFold(hash, want) || state != ObservedFinished:
		return ErrListIncomplete
	}
	return nil
}

// ErrFilesIncomplete: whole answers about an item that has finished name no
// usable file list: they do not name the item, or name no file, one without a
// name, fewer links than files selected, one archive, or what cannot be read as
// a list (null). It says nothing of the files, so they are asked for again.
// Everything else, an answer in part (withKeepWhole), a refusal or an error, is a
// read that failed: ErrListIncomplete, or its own error.
var ErrFilesIncomplete = fmt.Errorf("debrid: the item's files are not listed in full: %w", ErrListIncomplete)

// keepNotListed is err from the file list of an item that has finished. What
// was read whole and is no list is an incomplete one.
func keepNotListed(err error) error {
	if errors.Is(err, ErrListIncomplete) && !errors.Is(err, ErrFilesIncomplete) {
		return ErrFilesIncomplete
	}
	return err
}

// keepUnlisted reports a file list that is not complete: it has no file, or
// one without a name.
func keepUnlisted(files []File) bool {
	return len(files) == 0 || slices.ContainsFunc(files, func(f File) bool { return f.Path == "" })
}

// keepNoFile stands for the files of a finished item that Keep can never use:
// the provider serves them as one archive, or their list cannot be recorded.
// KeepChoose takes no file without a size, whatever the target names, so the
// item is unusable and not merely unread. It says nothing of what the item has: only
// who chooses a file for a title may be given it, never who compares two items.
func keepNoFile() []KeepFile { return []KeepFile{{Path: "archive.zip", Selected: true}} }

// errKeepNoFile is what keepFiles says of such an item. For anyone who does not ask
// for it, it is a list that could not be read whole.
var errKeepNoFile = fmt.Errorf("debrid: the files of the item cannot be recorded: %w", ErrListIncomplete)

// keepPath is a file path as Keep's inventory normalizes it.
func keepPath(p string) string {
	return strings.TrimLeft(strings.ReplaceAll(p, "\\", "/"), "/")
}

// keepListMax is the most files an item Keep uses may have.
const keepListMax = 4096

// keepListPath is p normalized, and whether Keep can record it: not empty,
// not too long, and not a link.
func keepListPath(p string) (string, bool) {
	p = keepPath(p)
	return p, p != "" && len(p) <= 1024 && !strings.Contains(p, "://")
}

// keepList is an item's complete file list as Keep chooses from it, its
// paths normalized. false: a path cannot be recorded or names two files, or
// there are too many.
func keepList(files []File) ([]File, bool) {
	if len(files) > keepListMax {
		return nil, false
	}
	list, seen := slices.Clone(files), make(map[string]bool, len(files))
	for i := range list {
		path, ok := keepListPath(list[i].Path)
		if !ok || seen[path] {
			return nil, false
		}
		list[i].Path, seen[path] = path, true
	}
	return list, true
}

// ChooseKeepFile follows ChooseFile's numbering rules. Without a playback
// check Keep cannot take the final unnumbered single-video fallback.
func ChooseKeepFile(files []File, target *core.ReleaseTarget) (File, error) {
	return chooseFile(files, target, false)
}

// errKeepNotChosen: Keep's chooser does not take the file for the title.
var errKeepNotChosen = fmt.Errorf("debrid: Keep's chooser does not take the file for this title: %w", core.ErrWrongContent)

// KeepChoose is Keep's file choice on an item's complete file list: the
// one rule a Keep add and its file selection choose by and Keep binds a file
// with, so no add downloads what the binding then refuses. It is that of
// KeepChoosePicked, and takes no file that is named as another title's (ofAnotherTitle) and
// no episode from another show's folder (ofAnotherShow). It chooses from the checked, normalized list
// (keepList) and returns the file as given. A disc release's one image, as Play takes it
// (chooseReleaseFileWith), else ChooseKeepFile's numbering rules (no
// unnumbered single-video fallback) under the release's target, filled from
// an episode title when it names no episode; the chosen file has a size; for
// an episode, an unqualified episode number in a multi-season pack counts
// only in the requested season (the release name's own, when no folder names
// one), and, without an explicit file, no second copy may be chosen as well.
// Of rel it reads only the name and the target, which an add records: a
// later pass that rebuilds the release from them chooses the same. t may be
// nil.
func KeepChoose(files []File, rel core.Release, t *core.Title) (File, error) {
	f, err := KeepChoosePicked(files, rel, t)
	if err == nil && t != nil && (ofAnotherTitle(f.Path, files, rel, t) || t.Type == core.TypeEpisode && ofAnotherShow(f.Path, files, rel, t)) {
		return f, errKeepOtherShow
	}
	return f, err
}

// KeepChoosePicked is the choice of a release that a person picked for t: whose it is
// was theirs to say. A kept Play checks its binding by the same (heldChosen), for what is
// bound was judged before.
func KeepChoosePicked(files []File, rel core.Release, t *core.Title) (File, error) {
	return keepChoose(files, rel, t, nil)
}

// keepChooser is the choice for a release that a person picked for the title, or not.
func keepChooser(picked bool) func([]File, core.Release, *core.Title) (File, error) {
	if picked {
		return KeepChoosePicked
	}
	return KeepChoose
}

// KeepChooseNZB is that choice on the files of an NZB, picked by a person or not. A post often hides its
// file's name, so of a release that is one episode it also takes the only
// video there is, when neither its name nor a folder says a season or an
// episode, and playback takes it too (ChooseFile).
func KeepChooseNZB(files []File, rel core.Release, t *core.Title, picked bool) (File, error) {
	f, err := keepChooser(picked)(files, rel, t)
	if err == nil || t == nil || t.Type != core.TypeEpisode || rel.UsenetEpisodePack() || rel.Target != nil && rel.Target.PackID != "" {
		return f, err
	}
	list, ok := keepList(files)
	only := slices.IndexFunc(list, func(f File) bool { return isVideo(f.Path) })
	if !ok || only < 0 || slices.ContainsFunc(list[only+1:], func(f File) bool { return isVideo(f.Path) }) || list[only].Size <= 0 {
		return f, err
	}
	video := list[only].Path
	for _, name := range []string{path.Base(video), strings.ReplaceAll(video, "/", " ")} {
		if info := releaseparse.Parse(name); len(info.Seasons)+len(info.Episodes)+len(info.AbsoluteEpisodes) > 0 || info.AirDate != "" {
			return f, err
		}
	}
	target := core.ReleaseTarget{}
	if rel.Target != nil {
		target = *rel.Target
	}
	if target.Episode == 0 {
		target.Season, target.Episode, target.AbsoluteEpisode = t.Season, t.Episode, t.AbsoluteEpisode
	}
	if chosen, alone := ChooseFile(list, &target); alone != nil || chosen.Path != video || len(releaseparse.FolderSeasons(video)) > 0 {
		return f, err
	}
	return files[only], nil
}

// keepChoose is KeepChoosePicked. seasons, when set, count before the seasons of
// the release name (HeldChoice.Seasons).
func keepChoose(files []File, rel core.Release, t *core.Title, seasons []int) (File, error) {
	target := core.ReleaseTarget{}
	if rel.Target != nil {
		target = *rel.Target
	}
	episode := t != nil && t.Type == core.TypeEpisode
	if episode && target.Episode == 0 {
		target.Season, target.Episode = t.Season, t.Episode
		target.AbsoluteEpisode = t.AbsoluteEpisode
	}
	rel = core.Release{Name: rel.Name, Target: &target}
	if keepUnlisted(files) {
		return File{}, ErrFilesIncomplete
	}
	list, ok := keepList(files)
	if !ok {
		return File{}, errKeepNotChosen
	}
	chosen, err := chooseReleaseFileWith(list, rel, ChooseKeepFile)
	if err != nil {
		return chosen, err
	}
	at := slices.IndexFunc(list, func(f File) bool { return f.Path == chosen.Path })
	if at < 0 {
		return chosen, errKeepNotChosen
	}
	given := files[at]
	if chosen.Size <= 0 {
		return chosen, errKeepNotChosen
	}
	if !episode {
		return given, nil
	}
	// A ranked target identifies the requested season, not the season
	// of an unqualified E02 inside a multi-season pack.
	if t.Season > 0 {
		info := releaseparse.Parse(path.Base(chosen.Path))
		if len(info.Episodes) > 0 && len(info.Seasons) == 0 {
			if folder := releaseparse.FolderSeasons(chosen.Path); len(folder) > 0 {
				seasons = folder
			} else if len(seasons) == 0 {
				seasons = releaseparse.Parse(rel.Name).Seasons
			}
			if len(seasons) != 1 || seasons[0] != target.Season {
				return chosen, errKeepNotChosen
			}
		}
	}
	// A second independently resolvable copy is ambiguous. Keep all the
	// other files together so the chooser retains pack context.
	if target.ExactFile == "" && target.FileIndex == nil && target.FileSelector == nil {
		rest := slices.Delete(slices.Clone(list), at, at+1)
		if _, err := ChooseKeepFile(rest, &target); err == nil {
			return chosen, errKeepNotChosen
		}
	}
	return given, nil
}

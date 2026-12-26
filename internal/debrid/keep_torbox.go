package debrid

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// keepTBPage is how many torrents Keep asks TorBox for at once.
const keepTBPage = 1000

// Overlap consecutive pages so a moving list cannot silently skip a
// torrent. Start over when the overlap does not confirm; after three tries
// the rows the last try confirmed are kept and the listing is incomplete.
// The pages stop at the first that reaches the bound of the rows (53 pages, which the
// 80 requests a minute for this list have room for); the caller applies the bound to
// distinct ids after resolving repeats.
//
// shown is every row of every page as it was read, also of a try that was
// started over. ended: the pages came to an end.
func (p *torBox) keepTorrents(ctx context.Context) (rows, shown []keepListed[keepTBTorrent], ended bool, err error) {
	const size, overlap = keepTBPage, 50
	const pages = keepListMaxRows/(size-overlap) + 1
	q := url.Values{"bypass_cache": {"true"}, "files": {"false"}, "limit": {strconv.Itoa(size)}}
	for range 3 {
		rows = nil
		var unread error // a row it could not read, on any page
		for offset, page := 0, 0; ; offset, page = offset+size-overlap, page+1 {
			if page == pages {
				return rows, shown, true, errListOpen
			}
			q.Set("offset", strconv.Itoa(offset))
			data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/mylist", query: q, strict: true})
			if err != nil {
				return rows, shown, false, err
			}
			read, err := keepListedRows(data, func(t *keepTBTorrent) bool { return t.ID.String()+t.Hash != "" })
			shown = append(shown, read...)
			if read == nil || len(read) > size {
				return rows, shown, false, ErrListIncomplete
			}
			unread = cmp.Or(unread, err)
			if details, ok := ctx.Value(displayKey{}).(map[keepRowKey]ObservedDisplay); ok {
				if offset == 0 {
					for k := range details {
						if k.kind == ObservedTorrent {
							delete(details, k)
						}
					}
				}
				ds := displayRows(data)
				for i, r := range read {
					details[keepRowKey{ObservedTorrent, keepTBID(r.Row.ID)}] = displayAt(ds, i)
				}
			}
			if offset != 0 {
				if len(read) < overlap || !sameKeepPage(rows[offset:], read[:overlap]) {
					break
				}
				for i, r := range read[:overlap] {
					rows[offset+i] = laterTBRow(rows[offset+i], r)
				}
				read = read[overlap:]
			}
			rows = append(rows, read...)
			if len(rows) < offset+size {
				return rows, shown, true, unread
			}
		}
	}
	return rows, shown, false, errKeepListChanged
}

// laterTBRow is a row two pages both show, as the matcher takes it: the later
// reading of it. One that was finished and now reads failed counts as still
// moving. A reading that judges a kept copy takes neither
// (Observation.Contradicted).
func laterTBRow(earlier, later keepListed[keepTBTorrent]) keepListed[keepTBTorrent] {
	if earlier.State == ObservedFinished && later.State == ObservedFailed {
		later.State = ObservedTransfer
	}
	return later
}

func sameKeepPage(a, b []keepListed[keepTBTorrent]) bool {
	for i, r := range a {
		if r.Row.ID == "" || r.Row.ID != b[i].Row.ID || !strings.EqualFold(r.Row.Hash, b[i].Row.Hash) {
			return false
		}
	}
	return true
}

func keepTorBoxState(r tbTorrent) ObservedState {
	state := strings.ToLower(strings.TrimSpace(r.DownloadState))
	// The state string decides: an expired row also reads finished and not
	// present, as a healthy download does for a moment at its end.
	switch state {
	case "error", "failed", "missingfiles", "expired", "reported missing", "cancelled", "canceled":
		return ObservedFailed
	}
	// A stall can recover: it is moving. A failure with its reason, as "failed
	// (uploading)", is an end. With both flags the files are there in either
	// (Play reads such a row as ready).
	if failed := strings.HasPrefix(state, "failed ("); failed || strings.HasPrefix(state, "stalled") {
		switch {
		case r.DownloadPresent && r.DownloadFinished:
			return ObservedFinished
		case failed:
			return ObservedFailed
		}
		return ObservedTransfer
	}
	done := state == "completed" || state == "cached" || state == "seeding" || state == "downloaded"
	if r.DownloadPresent && (r.DownloadFinished || strings.HasSuffix(state, "up") || done) {
		return ObservedFinished
	}
	// Finished but not (yet) present is still moving.
	if r.DownloadFinished && done {
		return ObservedTransfer
	}
	if strings.HasPrefix(state, "queued") || strings.HasPrefix(state, "checking") || strings.HasPrefix(state, "paused") {
		return ObservedTransfer
	}
	switch state {
	case "allocating", "metadl", "downloading", "processing", "forceddl", "moving", "incomplete", "uploading":
		return ObservedTransfer
	}
	return ObservedUnknown
}

// keepTBTorrent is a TorBox torrent as Keep reads it.
type keepTBTorrent struct {
	tbTorrent
	Files json.RawMessage `json:"files"` // read by keepRows as tbFile
}

// keepTorrent reads torrent id for Keep: an answer that names it, or an
// error. Play's torrent takes any answer without one for a torrent that is
// gone.
func (p *torBox) keepTorrent(ctx context.Context, id string, reply *apiReply) (*keepListed[keepTBTorrent], error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/mylist", query: url.Values{"id": {id}, "bypass_cache": {"true"}}, reply: reply, strict: true})
	if err != nil {
		return nil, err
	}
	return keepOne(data, func(t *keepTBTorrent) bool { return id != "" && keepTBID(t.ID) == id })
}

func keepTBFiles(raw json.RawMessage) ([]tbFile, error) {
	return keepFileRows(raw, func(f *tbFile) string { return f.Name })
}

// keepQueueLimit is the explicit size of Keep's queue read, the page size
// of its list read. Whether getqueued honours a limit is not measured, so an
// answer of that many rows or more is never taken as the whole queue.
const keepQueueLimit = 1000

// keepQueue is Keep's one read of the TorBox queue: get (its method and
// reply) with the queue's path and query, decoded by keepTorBoxQueue.
func (p *torBox) keepQueue(ctx context.Context, get apiRequest) (rows []keepListed[tbQueued], list bool, err error) {
	get.path, get.strict = "/queued/getqueued", true
	get.query = url.Values{"type": {"torrent"}, "bypass_cache": {"true"}, "limit": {strconv.Itoa(keepQueueLimit)}}
	data, err := p.do(ctx, get)
	if err != nil {
		return nil, false, err
	}
	rows, list, err = keepTorBoxQueue(data)
	if details, ok := ctx.Value(displayKey{}).(map[keepRowKey]ObservedDisplay); ok {
		ds := displayRows(data)
		for i, r := range rows {
			details[keepRowKey{ObservedQueue, keepTBID(r.Row.ID)}] = displayAt(ds, i)
		}
	}
	return rows, list, err
}

// keepTorBoxQueue decodes a queue answer. Only an array is the queue: TorBox
// answers an empty one with "data":[] (recorded from an account). A missing
// or null field is incomplete, and so are, with their rows kept, a full page
// (the limit or more) and one entry written as a bare object, which is no list.
func keepTorBoxQueue(data []byte) (rows []keepListed[tbQueued], list bool, err error) {
	named := func(q *tbQueued) bool { return !keepQueuedTorrent(q) || q.ID != "" && q.Hash != "" }
	if bytes.HasPrefix(data, []byte("{")) {
		rows, _ = keepListedRows(slices.Concat([]byte("["), data, []byte("]")), named)
		return rows, false, ErrListIncomplete
	}
	rows, err = keepListedRows(data, named)
	if len(rows) >= keepQueueLimit {
		err = errListOpen
	}
	return rows, rows != nil, err
}

// keepQueuedTorrent reports a queue entry for a torrent: TorBox queues other
// downloads there too.
func keepQueuedTorrent(q *tbQueued) bool { return q.Type == "" || q.Type == "torrent" }

// keepTBID is Keep's exact TorBox id: the AllDebrid rule, as text. Play's
// tbID (which rounds and truncates) is not used here.
func keepTBID(n json.Number) string {
	if s := n.String(); reKeepNumericID.MatchString(s) {
		return s
	}
	return ""
}

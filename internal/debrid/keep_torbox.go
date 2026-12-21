package debrid

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Overlap consecutive pages so a moving list cannot silently skip a
// torrent. Discard the unstable snapshot before starting over.
func (p *torBox) keepTorrents(ctx context.Context) ([]tbTorrent, error) {
	const size, overlap = 1000, 50
	q := url.Values{"bypass_cache": {"true"}, "files": {"false"}, "limit": {strconv.Itoa(size)}}
	for range 3 {
		var rows []tbTorrent
		for offset := 0; ; offset += size - overlap {
			q.Set("offset", strconv.Itoa(offset))
			data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/mylist", query: q})
			if err != nil {
				return rows, err
			}
			page, err := decodeTorBoxTorrents(data)
			if err != nil {
				return rows, err
			}
			if page == nil || len(page) > size {
				return rows, ErrListIncomplete
			}
			if offset != 0 {
				if len(page) < overlap || !sameKeepPage(rows[offset:], page[:overlap]) {
					break
				}
				page = page[overlap:]
			}
			rows = append(rows, page...)
			if len(rows) > rdListMaxRows {
				return rows[:rdListMaxRows], ErrListIncomplete
			}
			if len(rows) < offset+size {
				return rows, nil
			}
		}
	}
	return nil, ErrListIncomplete
}

func sameKeepPage(a, b []tbTorrent) bool {
	for i, r := range a {
		if tbID(r.ID) == "" || tbID(r.ID) != tbID(b[i].ID) || !strings.EqualFold(r.Hash, b[i].Hash) {
			return false
		}
	}
	return true
}

func keepTorBoxState(r tbTorrent) ObservedState {
	state := strings.ToLower(strings.TrimSpace(r.DownloadState))
	switch state {
	case "error", "failed", "missingfiles", "expired", "reported missing", "cancelled", "canceled":
		return ObservedFailed
	}
	if strings.HasPrefix(state, "stalled") {
		return ObservedFailed
	}
	if r.DownloadPresent && (r.DownloadFinished || strings.HasSuffix(state, "up") || state == "completed" || state == "cached" || state == "seeding" || state == "downloaded") {
		return ObservedFinished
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

func keepTorBoxQueue(data []byte) ([]tbQueued, error) {
	rows, err := decodeTorBoxQueued(data)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 && bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return nil, ErrListIncomplete
	}
	return rows, nil
}

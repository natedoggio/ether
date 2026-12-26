package debrid

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
)

// keepRows is the one decoder of the arrays Keep reads: items, files, folder
// nodes and links. It returns one row for each element, in its place. An
// element that is null, does not decode, or lacks what identifies it (named)
// is a zero row, and the error is then errListOpen. Anything but an array is
// ErrListIncomplete. A caller that counts rows, such as a pager, still
// counts it.
//
// The rows beside an unreadable one are sightings: a listing shows them and
// proves nothing absent. A caller that picks one row, or a file by its place
// among the others, takes none of them.
func keepRows[T any](raw json.RawMessage, named func(*T) bool) ([]T, error) {
	rows, odd, err := keepElements(raw, named)
	for i := range odd {
		if odd[i] {
			var none T
			rows[i], err = none, errListOpen
		}
	}
	return rows, err
}

// keepListed is one row of an account listing. Its identity is read
// strictly; its state is Unknown when a field of the row has another type
// than the provider's own.
type keepListed[T any] struct {
	Row   T
	State ObservedState
}

// keepListedRows is keepRows for an account listing: a row that names its
// item and hash is kept whatever its state says. No rows at all (nil) is an
// answer that is not an array.
func keepListedRows[T any](raw json.RawMessage, named func(*T) bool) ([]keepListed[T], error) {
	rows, odd, err := keepElements(raw, named)
	if rows == nil {
		return nil, err
	}
	out := make([]keepListed[T], len(rows))
	for i, r := range rows {
		if out[i].Row = r; !odd[i] {
			out[i].State = classifyKeepRow(r)
		}
	}
	return out, err
}

// errKeepRow is a listing with a row that cannot be read at all.
var errKeepRow = fmt.Errorf("debrid: a row of the list cannot be read: %w", errListOpen)

// keepElements reads an array for both. odd marks a row that is named but has a
// field of another type, which is left out of it.
func keepElements[T any](raw json.RawMessage, named func(*T) bool) (rows []T, odd []bool, err error) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return nil, nil, ErrListIncomplete
	}
	rows, odd = make([]T, len(items)), make([]bool, len(items))
	for i, item := range items {
		var row T
		// null decodes into any type without an error.
		uerr := json.Unmarshal(item, &row)
		var other *json.UnmarshalTypeError
		if bytes.Equal(item, []byte("null")) || uerr != nil && !errors.As(uerr, &other) || !named(&row) {
			err = errKeepRow
			continue
		}
		rows[i], odd[i] = row, uerr != nil
	}
	return rows, odd, err
}

// keepOne is keepRows for the answer about one item, read as a listing reads
// it: named by its identity, with the state it could read or Unknown.
func keepOne[T any](raw json.RawMessage, named func(*T) bool) (*keepListed[T], error) {
	rows, err := keepListedRows(slices.Concat([]byte("["), raw, []byte("]")), named)
	if err != nil || len(rows) != 1 {
		return nil, errKeepLookupAnswer
	}
	return &rows[0], nil
}

// The file lists. Each is the whole list or an error, and a file is one with
// a name. A size the provider leaves out is unknown (0): the file has its
// place among the others and cannot be bound.

// keepRDFiles reads the files and links of a finished Real-Debrid torrent
// under Play's rule for a usable detail: some files selected, and one link
// of its own for each, in their order.
func keepRDFiles(files, links json.RawMessage) ([]File, error) {
	rows, linked, err := keepRDLinked(files, links)
	if err != nil {
		return nil, err
	}
	out := rdFiles(&rdInfo{Files: rows})
	n := 0
	for i := range out {
		if out[i].selected {
			out[i].Link = linked[n]
			n++
		}
	}
	return out, nil
}

// errKeepUnusable: the answer was read whole, and its selected files have no
// link each: the item was made as one archive. No file of it can be opened.
var errKeepUnusable = fmt.Errorf("debrid: the item has no link for each of its files: %w", ErrFilesIncomplete)

func keepRDFileRows(raw json.RawMessage) ([]rdFile, error) {
	rows, err := keepFileRows(raw, func(f *rdFile) string { return f.Path })
	if err == nil && slices.ContainsFunc(rows, func(f rdFile) bool { return f.ID <= 0 }) {
		return nil, ErrListIncomplete
	}
	return rows, err
}

func keepRDLinked(files, links json.RawMessage) ([]rdFile, []string, error) {
	rows, err := keepRDFileRows(files)
	if err != nil {
		return nil, nil, err
	}
	linked, err := keepRows(links, func(l *string) bool { return *l != "" })
	if err != nil {
		return nil, nil, err
	}
	n, seen := 0, map[string]bool{}
	for _, l := range linked {
		seen[l] = true
	}
	for _, f := range rows {
		if f.Selected == 1 {
			n++
		}
	}
	if n == 0 {
		return nil, nil, ErrFilesIncomplete
	}
	if n != len(linked) || n != len(seen) {
		return nil, nil, errKeepUnusable
	}
	return rows, linked, nil
}

// keepFileRows is keepRows for the files of an item. A whole list with no
// file, or with one that has no name, is there and of no use yet.
func keepFileRows[T any](raw json.RawMessage, name func(*T) string) ([]T, error) {
	rows, err := keepRows(raw, func(*T) bool { return true })
	if err == nil && (len(rows) == 0 || slices.ContainsFunc(rows, func(r T) bool { return name(&r) == "" })) {
		return nil, ErrFilesIncomplete
	}
	return rows, err
}

type keepADNode struct {
	N string          `json:"n"`
	S *int64          `json:"s"`
	L string          `json:"l"`
	E json.RawMessage `json:"e"` // a folder's nodes
}

// keepADFiles appends the files below prefix to out, folders flattened, no
// deeper than Play's magnetFiles goes. A folder is a node with a list of
// nodes and neither a link nor a size; a node with either is a file, whatever
// empty list it carries.
func keepADFiles(out []File, prefix string, raw json.RawMessage, depth int) ([]File, error) {
	if depth > 16 {
		return nil, ErrListIncomplete
	}
	nodes, err := keepRows(raw, func(*keepADNode) bool { return true })
	for _, n := range nodes {
		if err != nil {
			return nil, err
		}
		if n.N == "" {
			return nil, ErrFilesIncomplete
		}
		name := path.Join(prefix, n.N)
		if n.L == "" && n.S == nil {
			out, err = keepADFiles(out, name, n.E, depth+1)
			continue
		}
		var held []json.RawMessage
		if !keepJSONAbsent(n.E) && (json.Unmarshal(n.E, &held) != nil || len(held) > 0) {
			return nil, ErrListIncomplete // a file that holds nodes
		}
		f := File{ID: n.L, Path: name, Link: n.L, selected: n.L != ""}
		if n.S != nil {
			f.Size = *n.S
		}
		out = append(out, f)
	}
	return out, err
}

type keepDLFile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"downloadUrl"`
	// DownloadPercent is read by keepDLPercent.
	DownloadPercent json.RawMessage `json:"downloadPercent"`
}

// keepExplore is files for Keep: a file without a link too, not selected.
func (p *offcloud) keepExplore(ctx context.Context, id string, reply *apiReply) ([]File, error) {
	raw, err := p.keepExploreRows(ctx, id, reply)
	if err != nil {
		return nil, err
	}
	rows, err := keepFileRows(raw, func(f *ocFile) string { return f.Path + f.Name })
	if err != nil {
		return nil, err
	}
	files := make([]File, 0, len(rows))
	for _, f := range rows {
		files = append(files, File{ID: f.ID, Path: cmp.Or(f.Path, f.Name), Size: f.Size, Link: f.URL, selected: f.URL != ""})
	}
	return files, nil
}

// keepExploreRows is the list of keepExplore as it came.
func (p *offcloud) keepExploreRows(ctx context.Context, id string, reply *apiReply) (json.RawMessage, error) {
	if reply == nil {
		reply = &apiReply{}
	}
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/cloud/explore/" + url.PathEscape(id), query: url.Values{"format": {"detailed"}}, reply: reply, strict: true}, nil)
	if err != nil {
		if body := bytes.TrimSpace(reply.body); reply.status == http.StatusOK && json.Valid(body) && body[0] != '{' {
			return nil, ErrListIncomplete // the answer is the list, and an object may refuse it
		}
		return nil, err
	}
	raw := json.RawMessage(data)
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		var wrap struct {
			Files json.RawMessage `json:"files"`
		}
		if json.Unmarshal(data, &wrap) != nil {
			return nil, ErrListIncomplete
		}
		raw = wrap.Files
	}
	return raw, nil
}

// keepTorrinFiles reads the streams of a finished Torrin job.
func keepTorrinFiles(body []byte) ([]File, error) {
	var wrap struct {
		Streams json.RawMessage `json:"stream_urls"`
	}
	if json.Unmarshal(body, &wrap) != nil {
		return nil, ErrListIncomplete
	}
	rows, err := keepFileRows(wrap.Streams, func(s *torrinStream) string { return s.Name })
	if err != nil {
		return nil, err
	}
	files := make([]File, 0, len(rows))
	for _, s := range rows {
		files = append(files, File{ID: s.Name, Path: s.Name, Size: s.Size, Link: s.URL, selected: true})
	}
	return files, nil
}

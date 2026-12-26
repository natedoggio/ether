package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// The reads of one Keep add: the item it made or found, the item's files, and
// the account again after a duplicate. Play's readers take the first row, skip
// what they cannot read, and call an answer without the item gone. For Keep an
// answer that cannot be read whole decides nothing: the add stays open. These
// functions give Play its own reader and an admitted Keep add (keepSent) the
// strict one.

var (
	// errKeepItemGone is the provider's own answer that it holds no such item
	// (keepNoSuchItem). It is the only ErrGone that decides a Keep add.
	errKeepItemGone = errors.New("debrid: the provider holds no such item")
	// errKeepItemFailed is an item in a state the provider calls failed.
	errKeepItemFailed = errors.New("debrid: the provider reports the item as failed")
	// errKeepLinkRefused is a finished item whose file got no link. The item
	// is there: neither gone nor failed.
	errKeepLinkRefused = errors.New("debrid: the provider gave no link for the file")
)

// keepAdded is one read of an add's item. What an answer in part says is not
// known, and gone is only the provider's own answer.
func keepAdded(ctx context.Context, p Provider, read func(context.Context, *apiReply) error) error {
	ctx, whole := withKeepWhole(ctx)
	var reply apiReply
	err := read(ctx, &reply)
	switch {
	case err != nil && !keepDefinite(err) && !errors.Is(err, ErrFilesIncomplete):
		return err
	case !whole.complete():
		return ErrListIncomplete
	}
	return keepGoneBy(p, &reply, err)
}

// keepGoneBy marks err as proven gone when reply is p's own no-such-item
// answer, and passes it through keepGoneProved otherwise.
func keepGoneBy(p Provider, reply *apiReply, err error) error {
	if errors.Is(err, ErrGone) && keepNoSuchItem(p, reply, err) {
		return fmt.Errorf("%w: %w", errKeepItemGone, err)
	}
	return keepGoneProved(err)
}

// keepGoneProved is the one gate for "gone" on a Keep add's path, whatever
// adapter answered: without the provider's own proof it is an answer that
// does not name the item, so nothing is closed and nothing added again.
func keepGoneProved(err error) error {
	if errors.Is(err, ErrGone) && !errors.Is(err, errKeepItemGone) {
		return fmt.Errorf("%w (%v)", errKeepLookupAnswer, err)
	}
	return err
}

// keepLinked is the same gate for the link of a Keep add's file: the item was
// read as finished before, so no answer about the link says that it is gone.
func keepLinked(ctx context.Context, err error) error {
	if keepSent(ctx) && errors.Is(err, ErrGone) {
		return fmt.Errorf("%w (%v)", errKeepLinkRefused, err)
	}
	return err
}

// keepEnded marks the end of an item a Keep add works on in a state the
// provider calls final. A remembered item that ended does not block the
// release (acquireOn).
func keepEnded(ctx context.Context, err error) error {
	if keepSent(ctx) {
		return fmt.Errorf("%w: %w", errKeepItemFailed, err)
	}
	return err
}

// keepUndecided reports a Keep add's failure that says nothing about its
// item, which then stays on the account.
func keepUndecided(ctx context.Context, err error) bool {
	return keepSent(ctx) && !keepDefinite(err)
}

// addedInfo reads the torrent an acquisition works on, with the files to
// choose from while it waits for a selection, and its files and links once it
// is finished.
func (p *realDebrid) addedInfo(ctx context.Context, id, hash string) (info *rdInfo, err error) {
	if !keepSent(ctx) {
		return p.info(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		r, err := p.keepInfo(ctx, id, reply)
		if err != nil {
			return err
		}
		if r.State == ObservedUnknown || !strings.EqualFold(r.Row.Hash, hash) {
			return errKeepLookupAnswer
		}
		info = &rdInfo{ID: r.Row.ID, Hash: r.Row.Hash, Status: r.Row.Status}
		switch r.State {
		case ObservedAwaitSelection:
			info.Files, err = keepRDFileRows(r.Row.Files)
			if errors.Is(err, ErrFilesIncomplete) {
				err = nil // the choice of a file says so, and the selection stops
			}
		case ObservedFinished:
			if restoresAccount(ctx, nil) {
				// The item is wanted, not a file of it: its links do not matter.
				info.Files, err = keepRDFileRows(r.Row.Files)
				break
			}
			info.Files, info.Links, err = keepRDLinked(r.Row.Files, r.Row.Links)
			err = keepNotListed(err)
		}
		return err
	})
	if err != nil {
		if errors.Is(err, ErrGone) {
			p.list.forget(id)
		}
		return nil, err
	}
	return info, nil
}

// addedStatus reads the magnet an acquisition works on.
func (p *allDebrid) addedStatus(ctx context.Context, id, hash string) (st *adMagnet, err error) {
	if !keepSent(ctx) {
		return p.status(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		r, err := p.keepMagnet(ctx, id, reply)
		if err != nil {
			return err
		}
		if r.State == ObservedUnknown || !strings.EqualFold(r.Row.Hash, hash) {
			return errKeepLookupAnswer
		}
		st = &adMagnet{ID: r.Row.ID, Hash: r.Row.Hash, StatusCode: *r.Row.StatusCode, UploadDate: adDate(r.Row.UploadDate)}
		return nil
	})
	return st, err
}

// adDate is an item's date as it came, "" for none.
func adDate(raw json.RawMessage) string {
	if s := strings.TrimSpace(string(raw)); s != "null" {
		return s
	}
	return ""
}

// addedFiles lists that magnet's files, in the form of files.
func (p *allDebrid) addedFiles(ctx context.Context, id, hash string) (files []File, err error) {
	if !keepSent(ctx) {
		return p.files(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		list, err := p.keepMagnetFiles(ctx, id, hash, reply)
		files = keepLinkedFiles(list)
		return keepNotListed(err)
	})
	return files, err
}

// keepLinkedFiles is the part of a whole list that Play's files lists.
func keepLinkedFiles(list []File) (files []File) {
	for _, f := range list {
		if f.Link != "" {
			f.selected = false // files does not say
			files = append(files, f)
		}
	}
	return files
}

// addedTorrent reads the torrent an acquisition works on. For a Keep add a
// torrent still moving reads as neither present nor finished, and failed
// reports a state TorBox calls failed, which Play has no use for.
func (p *torBox) addedTorrent(ctx context.Context, id, hash string) (t *tbTorrent, failed bool, err error) {
	if !keepSent(ctx) {
		t, err = p.torrent(ctx, id)
		return t, false, err
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		r, err := p.keepTorrent(ctx, id, reply)
		if err != nil {
			return err
		}
		if r.State == ObservedUnknown || !strings.EqualFold(r.Row.Hash, hash) {
			return errKeepLookupAnswer
		}
		row := r.Row.tbTorrent
		row.DownloadPresent, row.DownloadFinished = r.State == ObservedFinished, r.State == ObservedFinished
		if r.State == ObservedFinished {
			if row.Files, err = keepTBFiles(r.Row.Files); err != nil {
				return keepNotListed(err)
			}
		}
		t, failed = &row, r.State == ObservedFailed
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return t, failed, nil
}

// addedStatus reads the state of the cloud download an acquisition works on,
// as status words it.
func (p *offcloud) addedStatus(ctx context.Context, id string) (state string, err error) {
	if !keepSent(ctx) {
		return p.status(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, reply *apiReply) error {
		status, err := p.keepStatus(ctx, id, reply)
		if err != nil {
			return err
		}
		switch classifyKeepRow(keepCloudRow{Status: status}) {
		case ObservedUnknown:
			return errKeepLookupAnswer
		case ObservedFinished:
			state = "downloaded"
		case ObservedFailed:
			state = "error"
		default:
			state = "downloading"
		}
		return nil
	})
	return state, err
}

// addedFiles lists the files of a finished cloud download, in the form of
// files.
func (p *offcloud) addedFiles(ctx context.Context, id string) (files []File, err error) {
	if !keepSent(ctx) {
		return p.files(ctx, id)
	}
	err = keepAdded(ctx, p, func(ctx context.Context, _ *apiReply) error {
		// Its status said the item is there: no answer about its files
		// proves it gone.
		list, err := p.keepExplore(ctx, id, nil)
		files = keepLinkedFiles(list)
		for i := range files {
			if files[i].ID == "" {
				files[i].ID = files[i].Path
			}
		}
		return keepNotListed(err)
	})
	return files, err
}

// keepUploaded checks AllDebrid's answer to a Keep add's upload: one magnet,
// this release's, or the provider's refusal of this release. Anything else does not say
// what the upload made.
func keepUploaded(ctx context.Context, ms []adMagnet, err error) error {
	if err != nil || len(ms) != 1 || ms[0].Hash != "" && !strings.EqualFold(ms[0].Hash, keepTicketOf(ctx).hash) {
		return fmt.Errorf("alldebrid: unreadable upload answer: %w", ErrTransport)
	}
	return nil
}

// keepCloudNames reports whether link, Offcloud's in its answer to an add,
// names the torrent of the Keep add in ctx. No later answer about the item
// does, so one without it leaves the add open until the history shows the
// torrent. A Play goes on with any item.
func keepCloudNames(ctx context.Context, link string) bool {
	if !keepSent(ctx) {
		return true
	}
	hash, _ := keepCloudHash(link)
	return strings.EqualFold(hash, keepTicketOf(ctx).hash)
}

// keepCloudRefusal is what Offcloud's refusal of a Keep add says of its
// account and the torrent; err where it says neither. The words are not
// documented, so they go by what they are about, and the refused torrent is
// left out on this account alone. A Play's add keeps err.
func keepCloudRefusal(status int, e ocError, err error) error {
	lower := strings.ToLower(e.Error)
	says := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(lower, w) })
	}
	if status < http.StatusInternalServerError && !errors.Is(err, ErrAuth) && says("too many") && !says("request") && says("active", "download", "transfer") {
		return fmt.Errorf("offcloud: %s: %w", e.Error, ErrDownloadLimit) // not too many requests
	}
	if status >= http.StatusInternalServerError || errors.Is(err, ErrAuth) || errors.Is(err, ErrRateLimited) || errors.Is(err, ErrBlocked) {
		return err
	}
	for _, r := range []struct {
		is    error
		words []string
	}{
		{ErrTooLarge, []string{"too large", "too big", "file size", "torrent size", "size limit", "maximum size"}},
		{ErrStoredLimit, []string{"storage", "disk space", "space left", "enough space", "quota", "is full"}},
		{ErrDownloadLimit, []string{"limit", "maximum number", "simultaneous", "concurrent"}},
		{ErrAddRefused, []string{"invalid", "malformed", "unsupported", "not supported", "refused", "rejected", "not allowed", "could not", "unable to"}},
	} {
		if says(r.words...) {
			return fmt.Errorf("offcloud: %s: %w", e.Error, r.is)
		}
	}
	return err
}

// keepRemoved is what came of Keep's removal of an item, answered with err.
// Offcloud documents no removal and no answer to one, so the item is gone only
// when its own id says so (keepNoSuchItem).
func (p *offcloud) keepRemoved(ctx context.Context, id string, err error) error {
	if err != nil && !errors.Is(err, ErrGone) && !errors.Is(err, ErrTransport) {
		return err
	}
	// This read is no delete: the last check of one does not stand before it.
	status := ""
	err = keepAdded(context.WithValue(ctx, removeGuardKey{}, nil), p, func(ctx context.Context, reply *apiReply) (err error) {
		status, err = p.keepStatus(ctx, id, reply)
		return err
	})
	switch {
	case errors.Is(err, errKeepItemGone):
		return nil
	case err == nil:
		return fmt.Errorf("offcloud: cloud download %s is still there (%s) after its removal: %w", id, status, ErrTransport)
	}
	return fmt.Errorf("offcloud: removal not confirmed: %w", err)
}

// keepCloudState is an Offcloud status in the words of its adapter: "error"
// for a final failure and "" for one to be read again.
func keepCloudState(status string) string {
	switch classifyKeepRow(keepCloudRow{Status: status}) {
	case ObservedFinished:
		return "downloaded"
	case ObservedFailed:
		return "error"
	}
	return ""
}

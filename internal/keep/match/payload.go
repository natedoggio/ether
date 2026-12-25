package match

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Choose from the actual list before testing selection. Filtering first
// could turn a pack into a misleading single-file match or shift an index.
func choose(t *core.Title, r core.Release, files []debrid.KeepFile, picked bool) (debrid.File, keep.Selection, bool) {
	list, selection := fileList(files)
	// Keep's one file rule: the add chose by it.
	rule := debrid.KeepChoose
	if picked {
		rule = debrid.KeepChoosePicked
	}
	chosen, err := rule(list, r, t)
	if err != nil || !selection.Covers(chosen.Path) {
		return chosen, selection, false
	}
	return chosen, selection, true
}

// ofAnotherShow reports whether the choice for t refuses its file as another show's.
func ofAnotherShow(t *core.Title, r core.Release, files []debrid.KeepFile) bool {
	list, _ := fileList(files)
	_, err := debrid.KeepChoose(list, r, t)
	return debrid.KeepOtherShow(err)
}

// unusable reports a finished item whose non-empty file list Keep cannot
// bind for the title: the file choice takes nothing, the chosen file is
// not selected or the one the title was marked with, or the list is malformed.
// Reconciliation asks to adopt
// exactly such a list, so this is the one decision that ends what adoption
// can never take.
func unusable(t *core.Title, r core.Release, files []debrid.KeepFile, marked keep.Marked, picked bool) bool {
	f, _, ok := choose(t, r, files, picked)
	return len(files) > 0 && (!ok || !marked.Allows(r.TorrentInfoHash(), f.Path))
}

// fileList is an item's files as Keep's file choice reads them, and the
// selection on it. The choice refuses a list it cannot use.
func fileList(files []debrid.KeepFile) ([]debrid.File, keep.Selection) {
	var selection keep.Selection
	var list []debrid.File
	for _, f := range files {
		list = append(list, debrid.File{Path: f.Path, Size: f.Size})
		if f.Selected {
			selection.Paths = append(selection.Paths, f.Path)
		}
	}
	return list, selection
}

// Content reads what the records say now of torrent content hash as
// release releaseID (records), for reconciliation.
func Content(v vault.Store, stored func(ctx context.Context, hash, releaseID string) (bool, error)) func(ctx context.Context, hash, releaseID string) (debrid.KeepContent, error) {
	return func(ctx context.Context, hash, releaseID string) (debrid.KeepContent, error) {
		_, c, err := records(ctx, v, stored, hash, releaseID)
		return c, err
	}
}

// records is what is known now of torrent content hash as release
// releaseID, with its vault entry (empty when there is none). It is private
// when the entry says so, when a source showed it to this process as
// private, or when the descriptor stored for playing that release does
// (stored: Service.StoredPrivate, or nil). Dead content is never bound, so
// nothing of it is added or selected, its item is no progress, and an add
// already open for it ends as unusable.
func records(ctx context.Context, v vault.Store, stored func(ctx context.Context, hash, releaseID string) (bool, error), hash, releaseID string) (vault.Entry, debrid.KeepContent, error) {
	entry, err := alive(ctx, v, hash)
	c := debrid.KeepContent{Private: entry.Private || core.PrivateHashSeen(hash), Dead: errors.Is(err, vault.ErrDead)}
	if c.Dead {
		err = nil
	}
	if err == nil && !c.Private && !c.Dead && stored != nil {
		c.Private, err = stored(ctx, hash, releaseID)
	}
	return entry, c, err
}

// known is records for this pass: the one answer before an add, before a
// file selection and for a binding. The first one of a leader's term reads
// the stored descriptors whole (TermNote); while that fails there is no
// answer, so nothing leaves and nothing is bound.
func (p *pass) known(ctx context.Context, hash, releaseID string) (vault.Entry, debrid.KeepContent, error) {
	if err := p.StoredPrivates.once(ctx, p.Store); err != nil {
		return vault.Entry{}, debrid.KeepContent{}, err
	}
	return records(ctx, p.Vault, p.StoredPrivate, hash, releaseID)
}

// TermNote runs Note once for each leader's term, again after it failed. A
// term has its own leader store.
type TermNote struct {
	Note func(context.Context) error // debrid.Service.NoteStoredPrivate

	mu   sync.Mutex
	done *keep.Store
}

func (n *TermNote) once(ctx context.Context, term *keep.Store) error {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.done == term {
		return nil
	}
	err := n.Note(ctx)
	if err == nil {
		n.done = term
	}
	return err
}

// alive returns the vault entry of torrent content hash, empty when there is
// none, and vault.ErrDead when it is dead.
func alive(ctx context.Context, v vault.Store, hash string) (vault.Entry, error) {
	entry, err := v.Entry(ctx, vault.TorrentKey(hash))
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return vault.Entry{}, nil
	case err == nil && entry.Health == vault.HealthDead:
		return entry, vault.ErrDead
	}
	return entry, err
}

// A missing payload is recoverable from the item itself. Preserve richer
// metadata whenever the existing record already describes the chosen file.
// The vault entry is read first: a dead copy is never bound or revived. The
// record is private when the release or what is known of it says so, one
// step stricter than Play's per-copy rule, because an unattended job
// must not bind a public twin of a private torrent as public. A private
// record is written with a bare hash; tracker data is never carried over.
func (p *pass) descriptor(ctx context.Context, r core.Release, files []debrid.KeepFile, b keep.Binding, bound string) (vault.Key, bool, error) {
	key := vault.TorrentKey(r.InfoHash)
	entry, c, err := p.known(ctx, r.InfoHash, r.ID)
	if err == nil && c.Dead {
		err = vault.ErrDead
	}
	if err != nil {
		return "", false, err
	}
	private := r.Private || c.Private
	old, err := p.Vault.Get(ctx, key)
	// A pick of the copy the title is bound to (bound, pass.bound) keeps
	// the record as it is when it covers the file: a privacy-only rewrite
	// would change the record under the published binding before the pick
	// publishes. The pick itself stays private, and one published through
	// its own private add rewrites the record then (decision.seal).
	if err == nil && b.CoveredBy(old, key) && (!private || entry.Private || bound != "" && string(key) == bound) {
		return key, private, nil
	}
	if err != nil && !errors.Is(err, vault.ErrNotFound) && !errors.Is(err, vault.ErrPayloadMissing) {
		return "", false, err
	}
	var vs []vault.TorrentFile
	known := map[string]int{}
	if old != nil && old.Torrent != nil {
		if old.Torrent.InfoHash != r.InfoHash {
			return "", false, vault.ErrPayloadMissing
		}
		vs = slices.Clone(old.Torrent.Files)
		for i, f := range vs {
			known[f.Path] = i
		}
	}
	for _, f := range files {
		if i, ok := known[f.Path]; ok {
			if vs[i].Size > 0 && vs[i].Size != f.Size {
				return "", false, vault.ErrPayloadMissing
			}
			vs[i].Size = f.Size
			continue
		}
		vs = append(vs, vault.TorrentFile{Path: f.Path, Size: f.Size})
	}
	r.Private = private
	r.SetTorrentSource("", nil)
	r.MagnetURL = ""
	req := vault.TorrentRecord(r, vs, nil)
	if !private && old != nil && old.Torrent != nil {
		req.Torrent.Magnet = old.Torrent.Magnet
	}
	stored, err := p.rewrite(ctx, key, req)
	if err != nil {
		return "", false, err
	}
	rec, err := p.Vault.Get(ctx, key)
	if err != nil || stored != key || !b.CoveredBy(rec, key) {
		return "", false, vault.ErrPayloadMissing
	}
	return key, private, nil
}

// rewrite is the one way Keep writes a torrent record. Other titles can be
// bound to files of the same record: the proofs the former record gave them
// are carried over to the new one, whatever becomes of this job (a cancel,
// a settlement that fails).
func (p *pass) rewrite(ctx context.Context, key vault.Key, req vault.PutRequest) (vault.Key, error) {
	_, former, formerErr := vault.ReadTorrentFrame(ctx, p.Vault, key)
	stored, err := p.Vault.Put(ctx, req)
	if formerErr != nil {
		return stored, err // no record, so no proof by it
	}
	// Also after an error: the write can have committed.
	carry, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := p.Store.CarryProofs(carry, p.Vault, key, former); err != nil {
		slog.Warn("keep: titles on a rewritten record are no longer proven", "error", err)
	}
	return stored, err
}

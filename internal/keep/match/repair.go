package match

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A repair puts back the torrent a title has lost its last copy of
// (keep.Job.Repairs). It goes the way of every other job, from the look at what
// the accounts have to the add, with the one release its record names, and
// searches for nothing.

// lostRelease is that release, in place of a search: none if a block, a pin or a
// limit of the title's profile keeps it from the title now. Dead content is
// refused before an add (try).
func (p *pass) lostRelease(ctx context.Context, t *core.Title, profile string) ([]core.Release, error) {
	return p.stillFits(ctx, t, profile, p.repair)
}

// stillFits is what the title has lost, as a release: none if a rule of the title's
// keeps it from the title now.
func (p *pass) stillFits(ctx context.Context, t *core.Title, profile string, lost Resume) ([]core.Release, error) {
	rel := lost.release()
	if p.Bars != nil && p.Bars(t.Key, rel) {
		return nil, nil
	}
	if ok, err := p.withinLimits(t, profile, rel, lost.FileSize); err != nil || !ok {
		return nil, err
	}
	_, c, err := p.known(ctx, rel.InfoHash, rel.ID)
	if err != nil {
		return nil, err
	}
	rel.Private = rel.Private || c.Private
	return []core.Release{rel}, nil
}

// withinLimits asks whether the title's profile still takes rel. The record of a
// repair does not say that a torrent is a pack, so an episode goes by the size of
// its own file, if that is known.
func (p *pass) withinLimits(t *core.Title, profile string, rel core.Release, file int64) (bool, error) {
	if p.WithinLimits == nil {
		return true, nil
	}
	if file > 0 && t.Type == core.TypeEpisode {
		rel.Size = file
	}
	return p.WithinLimits(t, profile, rel)
}

// somethingLost asks once in a run whether any title has a loss.
func (p *pass) somethingLost(ctx context.Context) (bool, error) {
	if p.anyLost == nil {
		any, err := p.Store.AnyLost(ctx)
		if err != nil {
			return false, err
		}
		p.anyLost = &any
	}
	return *p.anyLost, nil
}

// readLost reads what the title of j has lost, if there is something to try again.
func (p *pass) readLost(ctx context.Context, j keep.Job) error {
	if any, err := p.somethingLost(ctx); err != nil || !any {
		return err
	}
	pick, err := p.Store.LostRelease(ctx, j.KeepID)
	if err != nil || !torrentHash(pick.Content) {
		return err
	}
	return json.Unmarshal([]byte(pick.Encode()), &p.lost)
}

// lostFirst puts the torrent that the title has lost before what its search found.
// Where it died it is not sent again (exclude); another account may have it or take
// it. As its source lists it now, if one does.
func (p *pass) lostFirst(ctx context.Context, t *core.Title, profile string, rows []core.Release) ([]core.Release, error) {
	lost := func(r core.Release) bool { return r.TorrentInfoHash() == p.lost.Content }
	if i := slices.IndexFunc(rows, lost); i >= 0 {
		return slices.Concat(rows[i:i+1], rows[:i], rows[i+1:]), nil
	}
	first, err := p.stillFits(ctx, t, profile, p.lost)
	return append(first, rows...), err
}

// recallLost has the lost item asked for once more, by its id. Keep's records
// name it as gone, and no list shows it.
func (p *pass) recallLost(ctx context.Context, hash string) error {
	account := p.repair.Account
	item, err := p.Store.LostItem(ctx, p.job.KeepID, account)
	if err != nil || item == "" {
		return err
	}
	if p.recalled == nil {
		p.recalled = map[string]map[string][]string{}
	}
	if p.recalled[account] == nil {
		p.recalled[account] = map[string][]string{}
	}
	p.recalled[account][hash] = append(p.recalled[account][hash], item)
	return nil
}

// boundAs says how the title comes to the copy d of rel. One that is put back is
// again what it was: a person's pick stays one, and the file goes by the number
// it was chosen by.
func (p *pass) boundAs(d *decision, rel core.Release, picked bool) {
	switch {
	case p.up != nil:
		d.release, d.binding.Better, d.binding.Beside = rel, p.up.why, p.up.held.Revision
	case p.repairs:
		d.binding.BoundBy = p.repair.By
		d.binding.Story = chosenBy(d.binding.Story, rel.Target)
	case picked:
		d.binding.BoundBy = keep.BoundByPick
	}
}

// asBound is an item's files for the title of the job, without those that others
// of the torrent have lost and that are of another size now: they stay lost.
func (p *pass) asBound(ctx context.Context, hash string, files []debrid.KeepFile) ([]debrid.KeepFile, error) {
	if any, err := p.somethingLost(ctx); err != nil || !any {
		return files, err
	}
	lost, err := p.Store.LostFiles(ctx, hash, p.job.KeepID)
	if err != nil || len(lost) == 0 {
		return files, err
	}
	files = slices.Clone(files)
	for i, f := range files {
		if slices.ContainsFunc(lost, func(b keep.BoundFile) bool { return b.Path == f.Path && b.Size != f.Size }) {
			files[i].Selected = false
		}
	}
	return files, nil
}

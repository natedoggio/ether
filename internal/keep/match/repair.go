package match

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// A repair puts back the torrent a title has lost its last copy of
// (keep.Job.Repairs). It goes the way of every other job, from the look at what
// the accounts have to the add, with the one release its record names, and
// searches for nothing.

// lostRelease is that release, in place of a search: none if a pin or a
// limit of the title's profile keeps it from the title now, or Ether found it to be of no
// use. What persons block is left out behind it, as of a search (match). Dead content is
// refused before an add (try).
func (p *pass) lostRelease(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
	return p.stillFits(ctx, t, as, p.repair)
}

// stillFits is what the title has lost, as a release: none if the title cannot have
// it now (Bars).
func (p *pass) stillFits(ctx context.Context, t *core.Title, as core.KeepAsker, lost Resume) ([]core.Release, error) {
	rel := lost.release()
	if p.Bars != nil && p.Bars(t.Key, rel) {
		return nil, nil
	}
	if ok, err := p.withinLimits(t, as, rel, lost.FileSize); err != nil || !ok {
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
func (p *pass) withinLimits(t *core.Title, as core.KeepAsker, rel core.Release, file int64) (bool, error) {
	if p.WithinLimits == nil {
		return true, nil
	}
	if file > 0 && t.Type == core.TypeEpisode {
		rel.Size = file
	}
	return p.WithinLimits(t, as, rel)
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
func (p *pass) lostFirst(ctx context.Context, t *core.Title, as core.KeepAsker, rows []core.Release) ([]core.Release, error) {
	lost := func(r core.Release) bool { return r.TorrentInfoHash() == p.lost.Content }
	if i := slices.IndexFunc(rows, lost); i >= 0 {
		return slices.Concat(rows[i:i+1], rows[:i], rows[i+1:]), nil
	}
	first, err := p.stillFits(ctx, t, as, p.lost)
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
	p.recall(account, hash, item)
	return nil
}

// recall has the item of a torrent looked at on the account, though no list shows it. forget
// takes that back, unless it was so before.
func (p *pass) recall(account, hash, item string) (forget func()) {
	if p.recalled == nil {
		p.recalled = map[string]map[string][]string{}
	}
	if p.recalled[account] == nil {
		p.recalled[account] = map[string][]string{}
	}
	before := p.recalled[account][hash]
	if slices.Contains(before, item) {
		return func() {}
	}
	p.recalled[account][hash] = append(slices.Clip(before), item)
	return func() { p.recalled[account][hash] = before }
}

// boundAs says how the title comes to the copy d of rel. One that is put back is
// again what it was: a person's pick stays one, and the file goes by the number
// it was chosen by.
func (p *pass) boundAs(d *decision, rel core.Release, picked bool) {
	switch {
	case p.up != nil:
		d.binding.Better, d.binding.Beside = p.up.why, p.up.held.Revision
	case p.repairs:
		d.binding.BoundBy = p.repair.By
		d.binding.Story = chosenBy(d.binding.Story, rel.Target)
	case picked:
		d.binding.BoundBy, d.binding.ChosenAt = keep.BoundByPick, p.chosen()
	}
}

// chosen is when a person picked the release that the job is for, zero if nobody did.
func (p *pass) chosen() time.Time {
	if p.job.Reason == keep.ReasonPicked {
		return p.job.CreatedAt
	}
	return time.Time{}
}

// refuses reports whether a person refuses title t of the job what r holds: now, also
// after a search or an add that took its time.
func (p *pass) refuses(t *core.Title, r core.Release) bool {
	if t.Type == core.TypeEpisode && t.Episode > 0 && (r.Target == nil || r.Target.Episode == 0) {
		var target core.ReleaseTarget
		if r.Target != nil {
			target = *r.Target
		}
		target.Season, target.Episode = t.Season, t.Episode
		r.Target = &target
	}
	return p.refusals.Covers(p.job.KeepID, t.Key, r, p.chosen())
}

// mayCome reports whether r may still be got for the job's version by the settings of now,
// which can be others than those it was searched for with. It is the last question before a
// torrent is added or an NZB is got. What the title has lost was there already: only its kind
// counts then, wherever it was listed. What the title may not have (mayTake) does not come.
func (p *pass) mayCome(t *core.Title, r core.Release) bool {
	if p.mayTake(r) != "" {
		return false
	}
	if hash := r.TorrentInfoHash(); p.repairs || hash != "" && hash == p.lost.Content {
		r.IndexerID = ""
	}
	return p.MayCome == nil || p.MayCome(t.Key, p.as, r)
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

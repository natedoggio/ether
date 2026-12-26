package match

import (
	"cmp"
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// An upgrade (keep.JobUpgrade) goes the way of every other job, with a rule of its
// own at both ends: of what its one search finds it only looks at releases that are
// better than the title's copy by their names, and wherever a copy is about to be
// bound that one is compared again, by the file it would really be. What was asked
// before stays as it is: the comparison comes last.

// maxBetter is how many releases an upgrade writes down of its search. Most are
// passed over without an add; how many it tries is the job's count (keep.Job.MayTry).
const maxBetter = 10

// upgrading is what the job of an upgrade goes by, as its step began.
type upgrading struct {
	profile string
	held    keep.BoundCopy
	left    map[string]bool // what the title let go before (keep.Store.Replaced)
	// lost: the title has lost its copy. What an open add brings is bound then as
	// for any title without one.
	lost bool
	film Film         // of a film
	why  core.KeepWhy // of the last file that was better, for its binding
	// over: its time is over, and it goes on only for an open add of its own. If nothing can
	// be compared by now, what that brings is not better.
	over bool
}

// readUpgrade reads that for the job j; nil for any other.
func (p *pass) readUpgrade(ctx context.Context, j keep.Job, profile string) (*upgrading, error) {
	if j.Kind != keep.JobUpgrade {
		return nil, nil
	}
	if p.Better == nil {
		return nil, runner.Permanent(errors.New("keep: incomplete matcher sources"))
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	up := upgrading{profile: profile, over: !now.Before(j.UpgradeUntil())}
	if up.lost, err = p.Store.HasNoCopy(ctx, j.KeepID, j.TitleKey); err != nil || up.lost {
		return &up, err
	}
	if up.held, err = p.Store.BoundCopy(ctx, j.KeepID, j.TitleKey); errors.Is(err, keep.ErrNotFound) {
		return nil, keep.ErrStale // its binding is another now
	} else if err == nil {
		up.left, err = p.Store.Replaced(ctx, j.KeepID)
	}
	return &up, err
}

// knows reports whether content is what the title has or let go before.
func (u *upgrading) knows(content string) bool {
	return content != "" && !u.lost && (content == u.held.Hold.ContentKey || u.left[content])
}

// better reports whether file of the release r is better than the title's copy; only
// the name of r is known without one.
func (p *pass) better(t *core.Title, r core.Release, file debrid.File) (bool, error) {
	if p.up == nil || p.up.lost {
		return true, nil
	}
	if p.up.knows(r.TorrentInfoHash()) {
		return false, nil
	}
	c, err := p.Better(t, p.up.profile, p.up.held.Copy(), core.KeepCopy{Name: r.Name, File: file.Path, Size: file.Size})
	if err != nil {
		if p.up.over {
			err = nil
		}
		return false, err
	}
	if c.Better {
		p.up.why = c.Why
	}
	return c.Better, nil
}

// unfit is what keeps the file that the choice for t takes of a torrent from the
// title, as the record of an attempt: it is another one than the torrent's name says
// (another), which is not asked of one that was judged before (vouched), or no better than the copy
// of an upgrade.
func (p *pass) unfit(t *core.Title, r core.Release, files []debrid.KeepFile, judged bool) (string, error) {
	if !judged && p.another(t, r, files) {
		return keep.WrongFile, nil
	}
	if p.up == nil {
		return "", nil
	}
	f, _, ok := choose(t, r, files, p.picked || judged)
	if !ok {
		return "", nil
	}
	if ok, err := p.better(t, r, f); err != nil || ok {
		return "", err
	}
	return keep.AttemptUnfit, nil
}

// betterOnes are those of rows that are better by their names, at most maxBetter.
func (p *pass) betterOnes(t *core.Title, rows []core.Release) (out []core.Release, _ error) {
	for _, r := range rows {
		if len(out) == maxBetter {
			break
		}
		if p.up.film.tooEarly(t, r) {
			continue
		}
		if ok, err := p.better(t, r, debrid.File{}); err != nil {
			return nil, err
		} else if ok {
			out = append(out, r)
		}
	}
	return out, nil
}

// lookBetter is the look of an upgrade: one search, and then what that found. One that
// nobody pressed for has what the feeds brought in place of a search.
func (p *pass) lookBetter(j keep.Job, l look) look {
	p.up.film = l.film
	if l.film.asks(j) {
		l.search = p.asked(j)
		return l
	}
	found, _ := j.Answer()
	again := p.again(found)
	if j.Automatic() {
		again = l.film.takes(again)
	}
	l.told, l.search = true, func(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
		rows, err := again(ctx, t, as)
		if err != nil {
			return nil, err
		}
		return p.betterOnes(t, rows)
	}
	return l
}

// barsUpgrade reports whether the title cannot have what an upgrade brings now (Bars).
func (p *pass) barsUpgrade(key core.RatingKey, r core.Release) bool {
	return p.up != nil && p.Bars != nil && p.Bars(key, r)
}

// upgradeCheck is asked under Keep's locks right before the choice d of an upgrade is
// written: no rule somebody set keeps it from the title since, Keep and the profile
// still replace copies, and it is still the better one.
func (p *pass) upgradeCheck(d decision) func() error {
	t := p.titled
	return func() error {
		if p.barsUpgrade(t.Key, d.release) {
			return keep.ErrStale
		}
		ok, err := p.better(t, d.release, debrid.File{Path: d.binding.FilePath, Size: d.binding.FileSize})
		if err != nil || !ok {
			return cmp.Or(err, keep.ErrStale)
		}
		return nil
	}
}

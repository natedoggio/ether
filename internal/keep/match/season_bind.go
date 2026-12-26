package match

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// BindEpisodes binds episodes of a kept show (its keep, and theirs), keep.BindMost
// at most, to the torrent content, which another title holds. Each gets its own
// file, by the proof the season's job goes by (namedOtherwise). It searches for
// nothing and lists no account, reads each item once and binds all in one
// transaction, while the season is as it was seen. After an error nothing is
// bound; it can be called again.
func (s Sources) BindEpisodes(ctx context.Context, show int64, seen keep.SeasonSeen, content string, keeps []int64) (map[int64]keep.Filled, error) {
	return s.bindEpisodes(ctx, show, 0, seen, []string{content}, keeps, false, nil)
}

// BetterEpisodes does the same for episodes that have their copies: each gets its file
// of the torrent if that is better, by the torrent's name first and then by the file
// itself, and may take the place of the copy (keep.Fill.Over). Without a better one it
// is FilledSkipped, with one that cannot take the place of the copy yet FilledWaits, and
// one that cannot be compared is passed over alone (keep.UnjudgedError); no account is asked for the files if there is nothing else by the name.
func (s Sources) BetterEpisodes(ctx context.Context, show int64, content string, keeps []int64) (map[int64]keep.Filled, error) {
	return s.bindEpisodes(ctx, show, 0, keep.SeasonSeen{}, []string{content}, keeps, true, nil)
}

// BindBeside has versions of one title, a film or an episode, choose among the torrents (contents) that
// they are bound to: each that misses its copy takes the best of them, and each that has one the best
// of those that are better, as with BetterEpisodes. All choose before one is bound, so two can have
// each other's. One whose own job waits is FilledByJob if there is one for it,
// and one whose job or add is at work FilledWaits. Nobody is searched for, and no account is listed.
// again reports whether a version that is told this looks once more: until then none of the others
// leaves the torrent that it could not judge.
func (s Sources) BindBeside(ctx context.Context, title core.RatingKey, contents []string, keeps []int64, again func(keep.Filled) bool) (map[int64]keep.Filled, error) {
	return s.bindEpisodes(ctx, 0, title, keep.SeasonSeen{}, contents, keeps, true, again)
}

// offers is a look of a few titles at torrents that are held already.
type offers struct {
	*pass
	beside   core.RatingKey // the title whose versions they are, 0 for episodes of a show
	show     core.RatingKey // theirs, else
	now      time.Time
	refusals keep.Refusals
	vacant   map[int64]keep.Vacancy // what may have a file
	over     map[int64]*keep.HeldCopy
	left     map[int64]map[string]bool // the torrents that these titles let go before
	unjudged map[int64]keep.Filled     // why one is not bound, by what was asked last (Fill.Allowed)
	said     error                     // and why
}

// offer is what one of the torrents has for them.
type offer struct {
	content, name string
	held          core.Release
	out           map[int64]keep.Filled // of each that it was looked at for
	files         map[int64]*heldFile   // what each can have of it
	record        decision
}

// heldFile is one of its files for a title.
type heldFile struct {
	wanted
	decision
}

// wanted is a title that wants a file, with the torrent as it was ranked for it.
type wanted struct {
	vacancy keep.Vacancy
	title   *core.Title
	row     core.Release
}

// better compares a file with the copy that the title has, if it has one.
func (l *offers) better(w wanted, c core.KeepCopy) (core.KeepComparison, error) {
	has := l.over[w.vacancy.KeepID]
	if has == nil {
		return core.KeepComparison{Better: true}, nil
	}
	return l.Better(w.title, has.Profile, has.Copy, c)
}

// mayHave is the one rule for whether a version may have a release now, by the settings as they are:
// "" if it may, FilledUnclear while Keep is off, which says nothing of the release, and
// FilledSkipped if the version takes none of its kind, or a pin or what Ether found of the release
// forbids it. Whether its indexer is in use is not asked (mayCome), for it can be there already. It
// does not wait, for it is asked under Keep's locks.
func (p *pass) mayHave(key core.RatingKey, as core.KeepAsker, r core.Release) keep.Filled {
	there := r
	there.IndexerID = ""
	switch {
	case p.On != nil && !p.On():
		return keep.FilledUnclear
	case p.Bars != nil && p.Bars(key, r):
		return keep.FilledSkipped
	case p.MayCome == nil || p.MayCome(key, as, there):
		return ""
	case r.Protocol != core.ProtocolUsenet || !p.MayCome(key, as, r): // a pinned NZB is known by its indexer, a torrent by its hash
		return keep.FilledSkipped
	}
	return ""
}

// bindEpisodes is the three of them: beside is the title of BindBeside, and copies are to be
// replaced.
func (s Sources) bindEpisodes(ctx context.Context, show int64, beside core.RatingKey, seen keep.SeasonSeen, contents []string, keeps []int64, copies bool, again func(keep.Filled) bool) (out map[int64]keep.Filled, err error) {
	keeps = slices.Compact(slices.Sorted(slices.Values(keeps)))
	out = map[int64]keep.Filled{}
	for _, id := range keeps {
		out[id] = keep.FilledSkipped
	}
	p := s.newPass()
	if p.invalid || p.RankHeld == nil || p.Episodes == nil && beside == 0 || copies && p.Better == nil {
		return out, errors.New("keep: incomplete matcher sources")
	}
	if len(keeps) > keep.BindMost {
		return out, fmt.Errorf("keep: more than %d episodes at once", keep.BindMost)
	}
	if core.ExplicitPlay(ctx) {
		return out, core.ErrSourceUnavailable
	}
	ctx, stop := context.WithTimeout(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep), stepTime)
	defer stop()
	l := &offers{pass: p, beside: beside, over: map[int64]*keep.HeldCopy{}, left: map[int64]map[string]bool{}, unjudged: map[int64]keep.Filled{}}
	defer func() { err = cmp.Or(err, l.said) }()
	if beside == 0 {
		kept, err := p.Store.Get(ctx, show)
		if err != nil {
			return out, err
		}
		l.show = kept.TitleKey
	}
	byJob := map[int64]bool{} // of the vacant ones, those whose own job takes it
	if copies {
		l.vacant = map[int64]keep.Vacancy{}
		have, err := p.Store.HeldCopies(ctx, keeps)
		if err != nil {
			return out, err
		}
		for _, c := range have {
			if l.left[c.KeepID], err = p.Store.Replaced(ctx, c.KeepID); err != nil {
				return out, err
			}
			l.vacant[c.KeepID], l.over[c.KeepID] = c.Vacancy, &c
		}
		if beside != 0 {
			missing, err := p.Store.MissingCopies(ctx, keeps)
			if err != nil {
				return out, err
			}
			for _, c := range missing {
				if c.Busy {
					out[c.KeepID] = keep.FilledWaits
				} else {
					l.vacant[c.KeepID], byJob[c.KeepID] = c.Vacancy, c.Job != 0
				}
			}
		}
	} else if l.vacant, err = p.Store.Vacancies(ctx, keeps); err != nil {
		return out, err
	}
	if len(l.vacant) == 0 {
		return out, nil
	}
	if l.now, err = p.Store.DatabaseTime(ctx); err != nil {
		return out, err
	}
	var titles []core.RatingKey
	for _, v := range l.vacant {
		titles = append(titles, v.TitleKey)
	}
	if l.refusals, err = p.Store.Refusals(ctx, titles...); err != nil {
		return out, err
	}
	files := debrid.WithKeepRequests(ctx, maxDetails)
	var of []*offer
	for _, content := range contents {
		// The record has to stay until the bindings name it.
		defer vault.Hold(p.Vault, string(vault.TorrentKey(content)))()
		o, err := l.offer(ctx, files, content, keeps)
		if err != nil {
			return out, err
		}
		of = append(of, o)
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	// Each chooses. What a job is to take stays where it is until then, and so does what one of them
	// cannot judge yet, and what the one chose that would leave it.
	chosen, stays := map[int64]*offer{}, map[string]bool{}
	for _, o := range of {
		for id, is := range o.out {
			if o.files[id] == nil && again != nil && again(is) {
				stays[o.content] = true
			}
		}
	}
	for _, id := range keeps {
		if _, ok := l.vacant[id]; !ok {
			continue
		}
		o := l.best(ctx, of, id)
		if o == nil {
			out[id] = noneOf(of, id)
		} else if byJob[id] {
			out[id], stays[o.content] = keep.FilledByJob, true
		} else {
			out[id], chosen[id] = keep.FilledUnclear, o
		}
	}
	for more := true; more; {
		more = false
		for id, o := range chosen {
			if c := l.over[id]; c != nil && stays[c.Content] {
				out[id], stays[o.content], more = keep.FilledWaits, true, true
				delete(chosen, id)
			}
		}
	}
	var fills []keep.HeldFills
	var checks []func() error
	for _, o := range of {
		var its []keep.Fill
		var proofs []*keep.Binding
		for _, id := range keeps {
			if chosen[id] != o {
				continue
			}
			f := o.files[id]
			f.binding.ReleaseID = f.row.ID
			its = append(its, keep.Fill{Vacancy: f.vacancy, Over: l.over[id], Binding: f.binding, Route: f.routes[0],
				Allowed: func() bool {
					if no := p.mayHave(f.title.Key, f.vacancy.KeepAsker, f.row); no != "" {
						l.unjudged[id] = no
						return false
					}
					is, err := l.better(f.wanted, core.KeepCopy{Name: o.name, File: f.binding.FilePath, Size: f.binding.FileSize})
					if err != nil {
						l.unjudged[id] = keep.Unjudged(&l.said, err)
					}
					return err == nil && is.Better
				}})
		}
		for i := range its {
			proofs = append(proofs, &its[i].Binding)
		}
		if len(its) > 0 && keep.Verify(ctx, p.Vault, vault.TorrentKey(o.content), proofs...) && p.privacyHolds(ctx, o.record) {
			fills, checks = append(fills, keep.HeldFills{Content: o.content, Fills: its}), append(checks, o.record.publicationCheck(p.accounts))
		}
	}
	if err := ctx.Err(); err != nil || len(fills) == 0 {
		return out, err
	}
	check := func() error {
		for _, still := range checks {
			if err := still(); err != nil {
				return err
			}
		}
		return nil
	}
	var bound []int64
	if beside != 0 {
		bound, err = p.Store.BindVersions(ctx, fills, check)
	} else {
		bound, err = p.Store.BindHeld(ctx, show, seen, fills[0].Content, fills[0].Fills, check)
	}
	if err != nil {
		return out, err
	}
	for _, o := range fills {
		for _, f := range o.Fills {
			out[f.KeepID] = cmp.Or(l.unjudged[f.KeepID], keep.FilledSkipped) // else it changed meanwhile
			if f.Over == nil || slices.Contains(bound, f.KeepID) {
				continue
			}
			if no, err := p.Store.Refused(ctx, *f.Over); err != nil {
				return out, err
			} else if no == keep.RefusedNow || l.unjudged[f.KeepID] == keep.FilledWaits {
				out[f.KeepID] = keep.FilledWaits
			}
		}
	}
	for _, id := range bound {
		out[id] = keep.FilledBound
	}
	return out, nil
}

// best is the torrent that a title takes, nil for none: the first by its profile, but another one that
// is better than that by the comparison that replaces copies, so that it is not replaced next.
func (l *offers) best(ctx context.Context, of []*offer, id int64) *offer {
	var can []*offer
	var held []core.Release
	for _, o := range of {
		if o.files[id] != nil {
			can, held = append(can, o), append(held, o.held)
		}
	}
	if len(can) < 2 {
		return append(can, nil)[0]
	}
	f := can[0].files[id]
	if rows, err := l.RankHeld(ctx, f.title, f.vacancy.KeepAsker, held); err == nil {
		place := func(o *offer) int {
			at := slices.IndexFunc(rows, func(r core.Release) bool { return r.TorrentInfoHash() == o.held.TorrentInfoHash() })
			if at < 0 {
				return len(rows)
			}
			return at
		}
		slices.SortStableFunc(can, func(a, b *offer) int { return cmp.Compare(place(a), place(b)) })
	}
	copyOf := func(o *offer) core.KeepCopy {
		b := o.files[id].binding
		return core.KeepCopy{Name: o.name, File: b.FilePath, Size: b.FileSize}
	}
	best := can[0]
	for _, o := range can[1:] {
		if l.Better == nil {
			break
		}
		if is, err := l.Better(f.title, f.vacancy.Profile, copyOf(best), copyOf(o)); err == nil && is.Better {
			best = o
		}
	}
	return best
}

// noneOf is what the offers say of a title that takes none of them: one that it may have later comes
// before one that nobody can tell of now, and that before a no.
func noneOf(of []*offer, id int64) (out keep.Filled) {
	for _, o := range of {
		if is := o.out[id]; out == "" || is == keep.FilledWaits || is == keep.FilledUnclear && out != keep.FilledWaits {
			out = is
		}
	}
	return out
}

// offer looks at the torrent content for those that may have a file and are not bound to it. files
// is the context for reading those.
func (l *offers) offer(ctx, files context.Context, content string, keeps []int64) (*offer, error) {
	p := l.pass
	o := &offer{content: content, out: map[int64]keep.Filled{}, files: map[int64]*heldFile{}}
	out := o.out
	var ids []int64
	for _, id := range keeps {
		if _, ok := l.vacant[id]; !ok {
			continue
		}
		out[id] = keep.FilledSkipped
		if c := l.over[id]; c == nil || c.Content != content && !l.left[id][content] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return o, nil
	}
	var not keep.Filled
	var its []keep.HeldFile
	var err error
	if l.beside != 0 {
		o.held, o.name, its, not, err = p.heldBeside(ctx, l.beside, content)
	} else {
		o.held, o.name, not, err = p.heldPack(ctx, l.show, content)
	}
	if err != nil {
		return o, err
	}
	if not != "" {
		for _, id := range ids {
			out[id] = not
		}
		return o, nil
	}
	held := o.held
	// Each title still without a file, with the torrent as it was ranked for it.
	var open []wanted
	for _, id := range ids {
		v := l.vacant[id]
		t, untitled := p.title(ctx, v.TitleKey)
		if ctx.Err() != nil {
			return o, ctx.Err()
		}
		if t == nil {
			if untitled.Err != nil {
				out[id] = keep.FilledUnclear
			}
			continue
		}
		if t.IsFutureRelease(l.now) || v.About.Other(keep.StoryOf(t)) {
			continue
		}
		// One that has a copy is compared as the title would call it.
		if is, err := l.better(wanted{v, t, held}, core.KeepCopy{Name: o.name}); err != nil {
			out[id] = keep.Unjudged(&l.said, err)
			continue
		} else if !is.Better {
			continue
		}
		if c := l.over[id]; c != nil {
			switch no, err := p.Store.Refused(ctx, *c); {
			case err != nil:
				return o, err
			case no == keep.RefusedNow:
				out[id] = keep.FilledWaits
				continue
			case no != "":
				continue
			}
		}
		rows, err := p.RankHeld(ctx, t, v.KeepAsker, []core.Release{held})
		if err != nil {
			out[id] = keep.FilledUnclear
		} else if len(rows) == 0 || l.refusals.Covers(id, t.Key, rows[0], time.Time{}) {
			continue
		} else if no := p.mayHave(t.Key, v.KeepAsker, rows[0]); no != "" {
			out[id] = no
		} else {
			open = append(open, wanted{v, t, rows[0]})
		}
	}
	if len(open) == 0 {
		return o, ctx.Err()
	}
	if err := p.load(ctx, l.now); err != nil {
		return o, err
	}
	type taken struct {
		heldItem
		with []*heldFile
	}
	var items []taken
	read, there, worse := false, map[int64]bool{}, map[int64]bool{}
	unjudged := map[int64]keep.Filled{}           // by this torrent
	take := func(f *heldFile, it heldItem) bool { // a file that is no other title's
		if l.beside != 0 {
			return f.addHeld(f.title, f.row, it, its, l.now, keep.Marked{})
		}
		return f.addItem(f.title, f.row, it.on, it.id, it.files, l.now, keep.Marked{}, false) && !namedOtherwise(f.binding.FilePath, f.title, f.row, it.files)
	}
	partly, unread := p.heldItems(files, held, func(it heldItem) func() bool {
		read = true
		var here []*heldFile
		var rest []wanted
		for _, w := range open {
			f := &heldFile{wanted: w}
			if !take(f, it) {
				rest = append(rest, w)
				continue
			}
			is, err := l.better(w, core.KeepCopy{Name: o.name, File: f.binding.FilePath, Size: f.binding.FileSize})
			if err != nil {
				unjudged[w.vacancy.KeepID] = keep.Unjudged(&l.said, err)
			}
			if f.binding.Better = is.Why; !is.Better {
				worse[w.vacancy.KeepID] = true
				rest = append(rest, w)
				continue
			}
			here, there[w.vacancy.KeepID] = append(here, f), true
		}
		if len(here) == 0 {
			return nil
		}
		return func() bool {
			items, open = append(items, taken{it, here}), rest
			return len(open) == 0
		}
	})
	for _, w := range open {
		if worse[w.vacancy.KeepID] && !there[w.vacancy.KeepID] {
			out[w.vacancy.KeepID] = cmp.Or(unjudged[w.vacancy.KeepID], keep.FilledSkipped)
			continue // it has a file, which is no better
		}
		if out[w.vacancy.KeepID] = keep.FilledUnclear; read && !partly && unread == nil && !there[w.vacancy.KeepID] {
			out[w.vacancy.KeepID] = keep.FilledAbsent
		}
	}
	// The record is described once for each item, and read again once for all the files it has to
	// have.
	key := vault.TorrentKey(content)
	rec, err := p.Vault.Get(ctx, key)
	if err != nil {
		rec = nil // describe writes it anew, or says why not
	}
	for _, it := range items {
		for _, f := range it.with {
			out[f.vacancy.KeepID] = keep.FilledUnclear
		}
		// One the record does not list, if there is one: it lists all then.
		f := it.with[max(0, slices.IndexFunc(it.with, func(f *heldFile) bool { return !f.binding.CoveredBy(rec, key) }))]
		d := decision{binding: f.binding}
		err := p.describe(ctx, &d, held, it.files, l.now)
		if errors.Is(err, vault.ErrDead) {
			for id, was := range out {
				if was == keep.FilledUnclear || was == keep.FilledAbsent {
					out[id] = keep.FilledUseless
				}
			}
			clear(o.files)
			return o, nil
		}
		if err != nil {
			continue
		}
		o.record = d
		for _, f := range it.with {
			o.files[f.vacancy.KeepID] = f
		}
	}
	return o, nil
}

// heldBeside is the torrent content as a version of the title holds it, with the name of its hold
// and the files that versions of the title are bound to, or why none of the others gets one of it.
func (p *pass) heldBeside(ctx context.Context, title core.RatingKey, content string) (r core.Release, name string, its []keep.HeldFile, not keep.Filled, err error) {
	h, _, err := p.Store.TorrentHold(ctx, content)
	switch {
	case errors.Is(err, keep.ErrNotFound) || err == nil && h.VaultKey == "":
		return r, h.Name, nil, keep.FilledUnclear, nil
	case err != nil:
		return r, h.Name, nil, "", err
	}
	t, untitled := p.title(ctx, title)
	if t == nil && untitled.Err != nil {
		return r, h.Name, nil, keep.FilledUnclear, ctx.Err()
	} else if t == nil {
		return r, h.Name, nil, keep.FilledSkipped, nil
	}
	if its, err = p.Store.HeldBeside(ctx, title, keep.StoryOf(t), ""); err != nil {
		return r, h.Name, nil, "", err
	}
	// Without a version whose binding is good for the episode nobody has it of another. That can
	// be so for the time of a second look.
	if its = slices.DeleteFunc(its, func(f keep.HeldFile) bool { return f.ContentKey != h.ContentKey }); len(its) == 0 {
		return r, h.Name, nil, keep.FilledUnclear, nil
	}
	r, err = p.recorded(ctx, h)
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return r, h.Name, nil, keep.FilledUnclear, nil
	case errors.Is(err, vault.ErrDead):
		return r, h.Name, nil, keep.FilledUseless, nil
	}
	return r, h.Name, its, "", err
}

// heldPack is the torrent content as another title holds it, with the name of its hold,
// or why none of the show's episodes gets a file of it.
func (p *pass) heldPack(ctx context.Context, show core.RatingKey, content string) (r core.Release, name string, not keep.Filled, err error) {
	h, picked, err := p.Store.TorrentHold(ctx, content)
	switch {
	case errors.Is(err, keep.ErrNotFound) || err == nil && h.VaultKey == "":
		return r, h.Name, keep.FilledUnclear, nil
	case err != nil:
		return r, h.Name, "", err
	case picked:
		return r, h.Name, keep.FilledSkipped, nil // for its title alone
	case !keep.SeveralEpisodes(h.Name):
		return r, h.Name, keep.FilledUseless, nil
	}
	episodes, err := p.Episodes(ctx, show)
	if err != nil {
		return r, h.Name, "", err
	}
	otherwise, err := p.numberedOtherwise(ctx, episodes)
	if err != nil {
		return r, h.Name, "", err
	}
	if otherwise[h.VaultKey] {
		return r, h.Name, keep.FilledUseless, nil
	}
	r, err = p.recorded(ctx, h)
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return r, h.Name, keep.FilledUnclear, nil
	case errors.Is(err, vault.ErrDead):
		return r, h.Name, keep.FilledUseless, nil
	}
	return r, h.Name, "", err
}

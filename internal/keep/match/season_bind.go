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
	return s.bindEpisodes(ctx, show, seen, content, keeps, false)
}

// BetterEpisodes does the same for episodes that have their copies: each gets its file
// of the torrent if that is better, by the torrent's name first and then by the file
// itself, and may take the place of the copy (keep.Fill.Over). Without a better one it
// is FilledSkipped, with one that cannot take the place of the copy yet FilledWaits, and
// one that cannot be compared is passed over alone (keep.UnjudgedError); no account is asked for the files if there is nothing else by the name.
func (s Sources) BetterEpisodes(ctx context.Context, show int64, content string, keeps []int64) (map[int64]keep.Filled, error) {
	return s.bindEpisodes(ctx, show, keep.SeasonSeen{}, content, keeps, true)
}

func (s Sources) bindEpisodes(ctx context.Context, show int64, seen keep.SeasonSeen, content string, keeps []int64, copies bool) (out map[int64]keep.Filled, err error) {
	var said error
	defer func() { err = cmp.Or(err, said) }()
	keeps = slices.Compact(slices.Sorted(slices.Values(keeps)))
	out = map[int64]keep.Filled{}
	for _, id := range keeps {
		out[id] = keep.FilledSkipped
	}
	p := s.newPass()
	if p.invalid || p.RankHeld == nil || p.Episodes == nil || copies && p.Better == nil {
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
	kept, err := p.Store.Get(ctx, show)
	if err != nil {
		return out, err
	}
	over := map[int64]*keep.HeldCopy{}
	var vacant map[int64]keep.Vacancy
	if copies {
		vacant = map[int64]keep.Vacancy{}
		have, err := p.Store.HeldCopies(ctx, keeps)
		if err != nil {
			return out, err
		}
		for _, c := range have {
			left, err := p.Store.Replaced(ctx, c.KeepID)
			if err != nil {
				return out, err
			}
			if c.Content != content && !left[content] {
				vacant[c.KeepID], over[c.KeepID] = c.Vacancy, &c
			}
		}
	} else if vacant, err = p.Store.Vacancies(ctx, keeps); err != nil {
		return out, err
	}
	if len(vacant) == 0 {
		return out, nil
	}
	held, name, not, err := p.heldPack(ctx, kept.TitleKey, content)
	if err != nil {
		return out, err
	}
	if not != "" {
		for id := range vacant {
			out[id] = not
		}
		return out, nil
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return out, err
	}
	// Each episode still without a file, with the torrent as it was ranked for it.
	type want struct {
		vacancy keep.Vacancy
		title   *core.Title
		row     core.Release
	}
	// The one of an episode that has a copy is compared as the title would call it.
	better := func(w want, file string, size int64) (core.KeepComparison, error) {
		c := over[w.vacancy.KeepID]
		if c == nil {
			return core.KeepComparison{Better: true}, nil
		}
		return p.Better(w.title, c.Profile, c.Copy, core.KeepCopy{Name: name, File: file, Size: size})
	}
	var titles []core.RatingKey
	for _, v := range vacant {
		titles = append(titles, v.TitleKey)
	}
	refusals, err := p.Store.Refusals(ctx, titles...)
	if err != nil {
		return out, err
	}
	var open []want
	for _, id := range keeps {
		v, ok := vacant[id]
		if !ok {
			continue
		}
		t, untitled := p.title(ctx, v.TitleKey)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if t == nil {
			if untitled.Err != nil {
				out[id] = keep.FilledUnclear
			}
			continue
		}
		if t.IsFutureRelease(now) || v.About.Other(keep.StoryOf(t)) {
			continue
		}
		if is, err := better(want{v, t, held}, "", 0); err != nil {
			out[id] = keep.Unjudged(&said, err)
			continue
		} else if !is.Better {
			continue
		}
		if c := over[id]; c != nil {
			switch no, err := p.Store.Refused(ctx, *c); {
			case err != nil:
				return out, err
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
		} else if len(rows) > 0 && !refusals.Covers(id, t.Key, rows[0], time.Time{}) {
			open = append(open, want{v, t, rows[0]})
		}
	}
	if len(open) == 0 {
		return out, ctx.Err()
	}
	if err := p.load(ctx, now); err != nil {
		return out, err
	}
	type found struct {
		want
		decision
	}
	type taken struct {
		heldItem
		with []*found
	}
	var items []taken
	read, there, worse := false, map[int64]bool{}, map[int64]bool{}
	unjudged := map[int64]keep.Filled{} // since the files are being read
	partly, unread := p.heldItems(debrid.WithKeepRequests(ctx, maxDetails), held, func(it heldItem) func() bool {
		read = true
		var here []*found
		var rest []want
		for _, w := range open {
			f := &found{want: w}
			if !f.addItem(w.title, w.row, it.on, it.id, it.files, now, keep.Marked{}, false) || namedOtherwise(f.binding.FilePath, w.title, w.row, it.files) {
				rest = append(rest, w)
				continue
			}
			is, err := better(w, f.binding.FilePath, f.binding.FileSize)
			if err != nil {
				unjudged[w.vacancy.KeepID] = keep.Unjudged(&said, err)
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
	// The record has to stay until the bindings name it. It is described once for
	// each item, and read again once for all the files it has to have.
	key := vault.TorrentKey(content)
	defer vault.Hold(p.Vault, string(key))()
	rec, err := p.Vault.Get(ctx, key)
	if err != nil {
		rec = nil // describe writes it anew, or says why not
	}
	var fills []keep.Fill
	var files []*keep.Binding
	var record decision
	for _, it := range items {
		for _, f := range it.with {
			out[f.vacancy.KeepID] = keep.FilledUnclear
		}
		// One the record does not list, if there is one: it lists all then.
		f := it.with[max(0, slices.IndexFunc(it.with, func(f *found) bool { return !f.binding.CoveredBy(rec, key) }))]
		d := decision{binding: f.binding}
		err := p.describe(ctx, &d, held, it.files, now)
		if errors.Is(err, vault.ErrDead) {
			for id, was := range out {
				if was == keep.FilledUnclear || was == keep.FilledAbsent {
					out[id] = keep.FilledUseless
				}
			}
			return out, nil
		}
		if err != nil {
			continue
		}
		record = d
		for _, f := range it.with {
			f.binding.ReleaseID = f.row.ID
			fills = append(fills, keep.Fill{Vacancy: f.vacancy, Over: over[f.vacancy.KeepID], Binding: f.binding, Route: f.routes[0],
				Allowed: func() bool {
					if p.Bars != nil && p.Bars(f.title.Key, f.row) {
						return false
					}
					is, err := better(f.want, f.binding.FilePath, f.binding.FileSize)
					if err != nil {
						unjudged[f.vacancy.KeepID] = keep.Unjudged(&said, err)
					}
					return err == nil && is.Better
				}})
		}
	}
	for i := range fills {
		files = append(files, &fills[i].Binding)
	}
	if err := ctx.Err(); err != nil || len(fills) == 0 {
		return out, err
	}
	if !keep.Verify(ctx, p.Vault, key, files...) || !p.privacyHolds(ctx, record) {
		return out, nil
	}
	bound, err := p.Store.BindHeld(ctx, show, seen, content, fills, record.publicationCheck(p.accounts))
	if err != nil {
		return out, err
	}
	for _, f := range fills {
		out[f.KeepID] = keep.FilledSkipped // it changed meanwhile
		if f.Over == nil || slices.Contains(bound, f.KeepID) {
			continue
		}
		if no, err := p.Store.Refused(ctx, *f.Over); err != nil {
			return out, err
		} else if no == keep.RefusedNow || unjudged[f.KeepID] == keep.FilledWaits {
			out[f.KeepID] = keep.FilledWaits
		}
	}
	for _, id := range bound {
		out[id] = keep.FilledBound
	}
	return out, nil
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

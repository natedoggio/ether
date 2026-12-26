package match

import (
	"context"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

func ofNZB(d decision) bool { return d.hold.Protocol == keep.UsenetProtocol }

// nzbAsk is a file of the server's that is looked for in the stored NZBs, and what they have for it.
// Two episodes can be in one file: that is one question with one answer.
type nzbAsk struct {
	copy   keep.ImportCopy
	titles []*lookedFor
	loose  bool // all of them are
	found  []nzbFit
	unsure bool // of another NZB nobody can tell
}

// nzbFit is a decision for each of the titles.
type nzbFit []decision

// findNZBs finds the files of titles in the stored NZBs that they can be from, an NZB at a time.
// The one that has the size of the server's file to the byte is that file: two of some gigabytes do
// not have the same number of bytes. A file without a size is the one that Ether's own record names
// (keep.ImportNZB.Post). Whether the articles are there is asked once the title is bound to it
// (keep.NZBUnasked). If two NZBs have the file, or one does and of another nobody can tell, neither
// is taken; nor is a file that two of the server's would be. The error can be core.ErrPlaybackFirst,
// if somebody plays and Usenet would have to be asked, keep.AccountsUnread, if Usenet does not
// answer, or keep.ErrOlderServer, if a live server does not know kept NZBs.
func (f *Finder) findNZBs(ctx context.Context, out *foundCopies, titles []lookedFor) error {
	p := out.pass
	var asks []*nzbAsk
	of := map[string][]*nzbAsk{}
	var keys []string
	for i := range titles {
		w := &titles[i]
		n := slices.IndexFunc(asks, func(a *nzbAsk) bool { return a.copy.File == w.copy.File && w.copy.File != 0 })
		if n >= 0 {
			asks[n].titles, asks[n].loose = append(asks[n].titles, w), asks[n].loose && w.loose
			continue
		}
		a := &nzbAsk{copy: w.copy, titles: []*lookedFor{w}, loose: w.loose}
		asks = append(asks, a)
		for _, n := range w.copy.NZBs {
			if of[n.Key] == nil {
				keys = append(keys, n.Key)
			}
			if !slices.Contains(of[n.Key], a) {
				of[n.Key] = append(of[n.Key], a)
			}
		}
	}
	if len(keys) == 0 || p.Usenet == nil || p.Usenet.Set() == "" {
		return nil
	}
	if p.Usenet.Known != nil {
		if known, err := p.Usenet.Known(ctx); err != nil {
			return err
		} else if !known {
			return keep.ErrOlderServer
		}
	}
	for _, key := range keys {
		if err := f.openNZB(ctx, out, vault.Key(key), of[key]); err != nil {
			return err
		}
	}
	for _, a := range asks {
		if len(a.found) != 1 || a.unsure {
			continue
		}
		file := a.found[0][0]
		if slices.ContainsFunc(asks, func(o *nzbAsk) bool {
			return o != a && slices.ContainsFunc(o.found, func(fit nzbFit) bool {
				return fit[0].hold.ContentKey == file.hold.ContentKey && fit[0].binding.FilePath == file.binding.FilePath
			})
		}) {
			continue
		}
		for i, w := range a.titles {
			out.copies[w.title.Key] = a.found[0][i]
		}
	}
	return nil
}

// openNZB looks for the files that are asked for in the NZB key. Which files it has is
// learned for all of them before any is proven: that writes the record anew, and a proof is
// of one record (keep.Verify).
func (f *Finder) openNZB(ctx context.Context, out *foundCopies, key vault.Key, asks []*nzbAsk) error {
	p, u := out.pass, out.pass.Usenet
	out.hold(p.Vault, string(key))
	unsure := func(a *nzbAsk, err error) {
		a.unsure = true
		for _, w := range a.titles {
			w.untold.torrent = errors.Join(w.untold.torrent, err)
		}
	}
	entry, err := p.Vault.Entry(ctx, key)
	if err == nil && entry.Health == vault.HealthDead {
		return nil
	}
	var rec *vault.Record
	if err == nil {
		rec, _, err = p.readNZB(ctx, key)
	}
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return nil
	case errors.Is(err, vault.ErrPayloadMissing): // it is on a server that is away
		for _, a := range asks {
			unsure(a, err)
		}
		return nil
	case err != nil:
		return err
	case vault.ContentKey(rec.NZB) != key:
		return nil // a source's own document, not a posting
	}
	files, learned := rec.Layout, false
	save := func() error {
		if !learned {
			return nil
		}
		learned = false
		return p.Vault.SetLayout(ctx, key, *files)
	}
	var sizes []int64
	for _, a := range asks {
		if size := a.copy.Size; size > 0 && !slices.Contains(sizes, size) {
			sizes = append(sizes, size)
		}
	}
	var videos []NZBVideo
	var unread error
	if len(sizes) > 0 {
		videos, unread = f.findIn(ctx, p, key, sizes)
	}
	for _, a := range asks {
		fit, err := func() (nzbFit, error) {
			rows, err := f.rows(ctx, p, a, vault.ReleaseFor(entry))
			if err != nil {
				unsure(a, err)
				return nil, nil
			} else if rows == nil {
				return nil, nil
			}
			var from []NZBVideo
			switch size := a.copy.Size; {
			case size <= 0:
				for _, n := range a.copy.NZBs {
					if n.Key == string(key) && n.Post > 0 {
						from = append(from, NZBVideo{Post: n.Post, Member: n.Member})
					}
				}
			case unread != nil:
				return nil, unread
			default:
				from = slices.DeleteFunc(slices.Clone(videos), func(v NZBVideo) bool { return v.Size != size })
			}
			other := func(names ...string) bool {
				for i, w := range a.titles {
					if a.copy.Size > 0 && saysOtherEpisode(w.title, rows[i].Target, names...) {
						return true
					}
				}
				return false
			}
			if len(from) != 1 || other(from[0].Name, from[0].In, entry.Name) {
				return nil, nil
			}
			m, ok := nzbFile(files, rec.NZB, from[0])
			if !ok {
				more, err := f.learnNZB(ctx, p, key, rec, rows[0], from[0])
				if err != nil || more == nil {
					return nil, err
				}
				if files != nil {
					var names []string
					for _, m := range files.Members {
						names = append(names, m.Name)
					}
					more.Keep(files, names)
				}
				files, learned = more, true
				if m, ok = nzbFile(files, rec.NZB, from[0]); !ok {
					return nil, nil
				}
			}
			if a.copy.Size > 0 && m.Size != a.copy.Size || other(m.Name) {
				return nil, nil
			}
			if lost, _, err := p.Store.LostNZB(ctx, key, m.Name, u.Set()); err != nil || lost {
				return nil, err
			}
			var fit nzbFit
			for i, w := range a.titles {
				r := rows[i]
				fit = append(fit, decision{
					hold:    keep.Hold{ReleaseID: r.ID, Protocol: keep.UsenetProtocol, ContentKey: string(key), VaultKey: string(key), Name: r.Name, Size: r.Size},
					binding: keep.Binding{ReleaseID: r.ID, FilePath: m.Name, FileSize: m.Size, BoundBy: keep.BoundByMatch, Story: keep.StoryOf(w.title)},
					routes: []keep.Route{{ProviderID: keep.UsenetProvider, AccountFP: keep.NZBUnasked, ItemID: keep.NZBItem(m.Name), Origin: keep.OriginServed,
						Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{m.Name}}}},
					private: true, // nobody tells of an NZB by its key
				})
			}
			return fit, nil
		}()
		var asked usenetSilent
		switch {
		case err == nil && fit != nil:
			a.found = append(a.found, fit)
		case err == nil:
		case ctx.Err() != nil:
			return errors.Join(ctx.Err(), save()) // what is learned stays
		case !errors.As(err, &asked):
			return errors.Join(err, save())
		case u.Serves != nil && u.Serves():
			unsure(a, asked.error)
		case !a.loose:
			return errors.Join(&keep.AccountsUnread{Providers: []string{keep.UsenetProvider}, Err: asked.error}, save())
		}
	}
	return save()
}

// usenetSilent is an error of what Usenet was asked for.
type usenetSilent struct{ error }

func (e usenetSilent) Unwrap() error { return e.error }

// rows are the release as a row for each title of a; none, if one of them cannot have it.
func (f *Finder) rows(ctx context.Context, p *pass, a *nzbAsk, stored core.Release) (out []core.Release, _ error) {
	stored.Name, stored.Info = foundName(a.copy.Name, stored.Name, nil), core.ReleaseInfo{}
	for _, w := range a.titles {
		p.refusals = w.refusals
		r, ok, err := f.known(ctx, p, w.title, stored)
		if err != nil || !ok {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// findIn asks Usenet for the videos of these sizes in the NZB key.
func (f *Finder) findIn(ctx context.Context, p *pass, key vault.Key, sizes []int64) ([]NZBVideo, error) {
	u := p.Usenet
	if u.Playing() {
		return nil, core.ErrPlaybackFirst
	}
	at, stop := context.WithTimeout(ctx, nzbTime)
	defer stop()
	full, err := p.Vault.Get(ctx, key) // with its passwords
	if err != nil {
		return nil, err
	}
	out, err := u.Find(at, full, sizes)
	switch {
	case err != nil && (u.Playing() || errors.Is(err, core.ErrPlaybackFirst)):
		return nil, core.ErrPlaybackFirst
	case err != nil:
		return nil, usenetSilent{err}
	}
	return out, nil
}

// nzbFile is the file of the layout l of an NZB that from names. One in an archive can lie wholly
// in other volumes of that than the one from names, and two archives can have one of the name.
func nzbFile(l *vault.Layout, of *nzb.NZB, from NZBVideo) (out vault.Member, ok bool) {
	if l == nil {
		return out, false
	}
	at := func(n int) (info nzb.FileInfo) {
		if n >= 0 && n < len(of.Files) && of.Files[n] != nil {
			info = of.Files[n].Info
		}
		return info
	}
	in := at(from.Post - 1)
	for _, m := range l.Members {
		if from.Member != "" && m.Name != from.Member || !slices.ContainsFunc(m.Extents, func(x vault.Extent) bool {
			info := at(x.File)
			return x.File == from.Post-1 || from.Member != "" && in.Kind.IsArchive() && info.Kind == in.Kind && info.SetName == in.SetName
		}) {
			continue
		}
		if ok {
			return vault.Member{}, false
		}
		out, ok = m, true
	}
	return out, ok
}

// learnNZB reads which files the NZB has, first the one that from names. No error and no layout: it has none.
func (f *Finder) learnNZB(ctx context.Context, p *pass, key vault.Key, rec *vault.Record, r core.Release, from NZBVideo) (*vault.Layout, error) {
	u := p.Usenet
	if u.Playing() {
		return nil, core.ErrPlaybackFirst
	}
	file := from.Member
	if n := from.Post - 1; file == "" && n >= 0 {
		if n >= len(rec.NZB.Files) || rec.NZB.Files[n] == nil {
			return nil, nil
		}
		file = rec.NZB.Files[n].Name
	}
	full, err := p.Vault.Get(ctx, key) // with its passwords
	if err != nil {
		return nil, err
	}
	at, stop := context.WithTimeout(ctx, nzbTime)
	defer stop()
	l, outcome, err := u.Layout(at, full, r, file, u.Playing)
	switch {
	case err != nil && (u.Playing() || errors.Is(err, core.ErrPlaybackFirst)):
		return nil, core.ErrPlaybackFirst
	case outcome != "":
		return nil, nil
	case err != nil:
		return nil, usenetSilent{err}
	}
	return l, nil
}

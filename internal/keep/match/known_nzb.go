package match

import (
	"context"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

func ofNZB(d decision) bool { return d.hold.Protocol == keep.UsenetProtocol }

// nzbFit is what a stored NZB has for one of the titles that are looked for.
type nzbFit struct {
	file   int // the server's
	found  []decision
	unsure bool // of another one nobody can tell
}

// findNZBs finds the files of titles in the stored NZBs that they can be from, an NZB at a
// time. It proves which file it is and not that its articles are there: that is asked once the
// title is bound to it (keep.NZBUnasked). If two NZBs have the file, or one does and of
// another nobody can tell, neither is taken; nor is a file that two of the server's would be. The error can be core.ErrPlaybackFirst, if
// somebody plays and Usenet would have to be asked, keep.AccountsUnread, if Usenet does not
// answer, or keep.ErrOlderServer, if a live server does not know kept NZBs.
func (f *Finder) findNZBs(ctx context.Context, out *foundCopies, titles []lookedFor) error {
	p := out.pass
	of := map[string][]int{}
	var keys []string
	for i, w := range titles {
		for _, n := range w.copy.NZBs {
			if of[n.Key] == nil {
				keys = append(keys, n.Key)
			}
			if !slices.Contains(of[n.Key], i) {
				of[n.Key] = append(of[n.Key], i)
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
	fits := make([]nzbFit, len(titles))
	for i, w := range titles {
		fits[i].file = w.copy.File
	}
	for _, key := range keys {
		if err := f.openNZB(ctx, out, vault.Key(key), titles, of[key], fits); err != nil {
			return err
		}
	}
	for i, fit := range fits {
		if len(fit.found) == 1 && !fit.unsure && !slices.ContainsFunc(fits, func(o nzbFit) bool {
			return slices.ContainsFunc(o.found, func(d decision) bool {
				return o.file != fit.file && d.hold.ContentKey == fit.found[0].hold.ContentKey && d.binding.FilePath == fit.found[0].binding.FilePath
			})
		}) {
			out.copies[titles[i].title.Key] = fit.found[0]
		}
	}
	return nil
}

// openNZB looks for the files of these titles (of) in the NZB key. Which files it has is
// learned for all of them before any is proven: that writes the record anew, and a proof is
// of one record (keep.Verify).
func (f *Finder) openNZB(ctx context.Context, out *foundCopies, key vault.Key, titles []lookedFor, of []int, fits []nzbFit) error {
	p, u := out.pass, out.pass.Usenet
	out.hold(p.Vault, string(key))
	unsure := func(i int, err error) {
		fits[i].unsure = true
		titles[i].untold.torrent = errors.Join(titles[i].untold.torrent, err)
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
		for _, i := range of {
			unsure(i, err)
		}
		return nil
	case err != nil:
		return err
	case vault.ContentKey(rec.NZB) != key:
		return nil // a source's own document, not a posting
	}
	// cannot is what becomes of the title i if Usenet does not say something of the NZB.
	cannot := func(i int, err error) error {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, core.ErrPlaybackFirst):
			return err
		case u.Serves != nil && u.Serves():
			unsure(i, err)
		case !titles[i].loose:
			return &keep.AccountsUnread{Providers: []string{keep.UsenetProvider}, Err: err}
		}
		return nil
	}
	var videos []NZBVideo
	var unlisted error
	listed := false
	list := func() ([]NZBVideo, error) {
		if !listed {
			if u.Playing() {
				return nil, core.ErrPlaybackFirst
			}
			at, stop := context.WithTimeout(ctx, nzbTime)
			defer stop()
			var full *vault.Record
			if full, unlisted = p.Vault.Get(ctx, key); unlisted == nil { // with its passwords
				videos, unlisted = u.Videos(at, full)
			}
			listed = true
		}
		return videos, unlisted
	}
	files, learned := rec.Layout, false
	save := func() error {
		if !learned {
			return nil
		}
		learned = false
		return p.Vault.SetLayout(ctx, key, *files)
	}
	for _, i := range of {
		w := &titles[i]
		from := w.copy.NZBs[slices.IndexFunc(w.copy.NZBs, func(n keep.ImportNZB) bool { return n.Key == string(key) })]
		r := vault.ReleaseFor(entry)
		r.Name = foundName(w.copy.Name, r.Name, nil)
		p.refusals = w.refusals
		r, ok, err := f.known(ctx, p, w.title, r)
		if err != nil {
			unsure(i, err)
			continue
		} else if !ok {
			continue
		}
		if from.Post == 0 || from.Member != "" {
			videos, err := list()
			if err != nil {
				if err := cannot(i, err); err != nil {
					return errors.Join(err, save()) // what is learned stays
				}
				continue
			}
			if from, ok = whichVideo(videos, from, w.copy.Size, r, w.title); !ok {
				continue
			}
		}
		m, ok := nzbFile(files, from)
		if !ok {
			more, err := f.learnNZB(ctx, p, key, rec, r, from)
			if err != nil {
				if err := cannot(i, err); err != nil {
					return errors.Join(err, save())
				}
			}
			if more == nil {
				continue
			}
			if files != nil {
				var names []string
				for _, m := range files.Members {
					names = append(names, m.Name)
				}
				more.Keep(files, names)
			}
			files, learned = more, true
			if m, ok = nzbFile(files, from); !ok {
				continue
			}
		}
		if w.copy.Size != 0 && m.Size != w.copy.Size {
			continue
		}
		if lost, _, err := p.Store.LostNZB(ctx, key, m.Name, u.Set()); err != nil {
			return err
		} else if lost {
			continue
		}
		fits[i].found = append(fits[i].found, decision{
			hold:    keep.Hold{ReleaseID: r.ID, Protocol: keep.UsenetProtocol, ContentKey: string(key), VaultKey: string(key), Name: r.Name, Size: r.Size},
			binding: keep.Binding{ReleaseID: r.ID, FilePath: m.Name, FileSize: m.Size, BoundBy: keep.BoundByMatch, Story: keep.StoryOf(w.title)},
			routes: []keep.Route{{ProviderID: keep.UsenetProvider, AccountFP: keep.NZBUnasked, ItemID: keep.NZBItem(m.Name), Origin: keep.OriginServed,
				Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{m.Name}}}},
			private: true, // nobody tells of an NZB by its key
		})
	}
	return save()
}

// whichVideo says which of all the videos of an NZB a file is that has this size: the one that
// its name gives the title, if the size does not speak against it. If without that one another
// would be taken as well, none is proven. What Ether's own download names only has to be there
// once by its name.
func whichVideo(videos []NZBVideo, from keep.ImportNZB, size int64, r core.Release, t *core.Title) (keep.ImportNZB, bool) {
	if from.Post > 0 {
		n := 0
		for _, v := range videos {
			if v.Member == from.Member {
				n++
			}
		}
		return from, n == 1
	}
	fits := func(but int) (int, bool) {
		var files []debrid.File
		for i, v := range videos {
			if i != but {
				files = append(files, debrid.File{Path: v.Name, Size: v.Size})
			}
		}
		f, err := debrid.KeepChooseNZB(files, r, t, false)
		i := slices.IndexFunc(videos, func(v NZBVideo) bool { return v.Name == f.Path })
		if err != nil || i < 0 {
			return -1, false
		}
		// An estimate is off by a few in a hundred at most.
		v := videos[i]
		return i, v.Size == size || v.About && max(v.Size-size, size-v.Size) < size/20
	}
	i, ok := fits(-1)
	if !ok || size <= 0 {
		return from, false
	}
	if _, two := fits(i); two {
		return from, false
	}
	from.Post, from.Member = videos[i].Post, videos[i].Member
	return from, true
}

// nzbFile is the file of a layout that from names. A member of an archive can lie wholly in
// later volumes than the first.
func nzbFile(l *vault.Layout, from keep.ImportNZB) (out vault.Member, ok bool) {
	if l == nil {
		return out, false
	}
	for _, m := range l.Members {
		if from.Member != "" && m.Name != from.Member || from.Member == "" && !slices.ContainsFunc(m.Extents, func(x vault.Extent) bool { return x.File == from.Post-1 }) {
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
func (f *Finder) learnNZB(ctx context.Context, p *pass, key vault.Key, rec *vault.Record, r core.Release, from keep.ImportNZB) (*vault.Layout, error) {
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
	}
	return l, err
}

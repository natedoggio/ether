package match

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Finder looks on the accounts for the copies that an import knows of. It adds nothing
// and searches for nothing. It is of one term of the leader, and used by one goroutine.
type Finder struct {
	Sources
	// Known gives a torrent or a stored NZB the target of a title: resolver.KnownForKeep.
	Known func(context.Context, *core.Title, core.Release) (core.Release, bool, error)
	// Names lists what the accounts call their torrents: debrid.Service.KeepAccountNames.
	Names func(context.Context) []debrid.KeepNames

	names  []debrid.KeepNames
	called map[string]string // a torrent's name, by its hash
	at     time.Time
}

const (
	// namesLife is how long a reading of the names serves.
	namesLife = time.Hour
	// namesRetry is how soon another is made after one that failed.
	namesRetry = 10 * time.Minute
	// maxNamed is how many torrents of one name are looked into.
	maxNamed = 8
)

// Forget lets go of the names, once there is no import any more.
func (f *Finder) Forget() { f.names, f.called, f.at = nil, nil, time.Time{} }

// Prepare reads what the accounts list, if that is not known: a person sees then which
// of them do not say all they have (debrid.Service.KeepCutLists).
func (f *Finder) Prepare(ctx context.Context) {
	if f.Names != nil {
		f.readNames(core.WithKeptBackground(ctx))
	}
}

func (f *Finder) readNames(ctx context.Context) {
	life := namesLife
	if slices.ContainsFunc(f.names, func(n debrid.KeepNames) bool { return n.Err != nil }) {
		life = namesRetry
	}
	if !f.at.IsZero() && time.Since(f.at) < life {
		return
	}
	f.names, f.called, f.at = f.Names(ctx), map[string]string{}, time.Now()
	for _, n := range f.names {
		maps.Copy(f.called, n.Listed)
	}
}

// untold is what keeps a title that was not found from counting as not there. There is no
// third thing: whatever else was asked was answered.
type untold struct {
	accounts []string // the providers of those that cannot be read, or gave no answer,
	why      error    // and why
	torrent  error    // what is not clear of one torrent alone
}

// note takes down what an account did not tell.
func (u *untold) note(a debrid.KeepInventory, err error) {
	switch {
	case a.Err != nil || a.Fingerprint == "" || a.ProviderID == "" || debrid.KeepUnasked(err):
		u.account(a.ProviderID, cmp.Or(a.Err, err, error(debrid.ErrListIncomplete)))
	case err != nil:
		u.torrent = errors.Join(u.torrent, err)
	}
}

func (u *untold) account(provider string, err error) {
	if !slices.Contains(u.accounts, provider) {
		u.accounts, u.why = append(u.accounts, provider), errors.Join(u.why, err)
	}
}

// Find looks for the copy of each title. A title that is not among the found ones is on no
// account, if the error is nil and there is nothing unclear of it (foundCopies.Unclear).
// An account that cannot be read is an error (keep.AccountsUnread), also one that takes no
// adds and one that no job waits for any more: what it has would be added elsewhere.
func (f *Finder) Find(ctx context.Context, wants []keep.ImportWant) (keep.ImportFound, error) {
	out := &foundCopies{pass: f.newPass(), copies: map[core.RatingKey]decision{}}
	p := out.pass
	p.imports, p.wrong, p.unlisted = true, map[string]bool{}, map[keep.OpenContent]bool{}
	if p.invalid || f.Known == nil || f.Names == nil {
		return nil, errors.New("keep: incomplete matcher sources")
	}
	if core.ExplicitPlay(ctx) {
		return nil, core.ErrSourceUnavailable
	}
	ctx = core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep)
	now, err := p.Store.DatabaseTime(ctx)
	if err == nil {
		err = p.load(ctx, now)
	}
	if err != nil {
		return nil, err
	}
	// One without items has nothing that a server put there.
	p.accounts = slices.DeleteFunc(p.accounts, func(a debrid.KeepInventory) bool { return a.Cached != nil })
	p.read(ctx, func() (decision, bool) { return decision{}, false })
	f.readNames(ctx)
	var unread untold
	var asked []lookedFor
	for _, w := range wants {
		t, untitled := p.title(ctx, w.Title)
		if err := cmp.Or(ctx.Err(), untitled.Err); err != nil {
			out.Close()
			return nil, err
		}
		if t == nil {
			continue // whether it is out yet does not matter: a copy that is there is there
		}
		if p.refusals, err = p.Store.Refusals(ctx, t.Key); err != nil {
			out.Close()
			return nil, err
		}
		asked = append(asked, lookedFor{title: t, copy: w.Copy, loose: w.Loose, refusals: p.refusals})
	}
	if err := f.findNZBs(ctx, out, asked); err != nil {
		out.Close()
		return nil, err
	}
	for _, w := range asked {
		t := w.title
		if out.Has(t.Key) {
			continue
		}
		p.untold, p.refusals = w.untold, w.refusals
		if err := f.findCopy(ctx, out, t, w.copy, now); err != nil {
			out.Close()
			return nil, err
		}
		if !out.Has(t.Key) {
			for _, id := range p.untold.accounts {
				unread.account(id, p.untold.why)
			}
			out.unclear = cmp.Or(out.unclear, p.untold.torrent)
		}
	}
	if len(unread.accounts) > 0 {
		out.Close()
		slices.Sort(unread.accounts)
		return nil, &keep.AccountsUnread{Providers: unread.accounts, Err: unread.why}
	}
	return out, ctx.Err()
}

// lookedFor is a title that an import has looked for.
type lookedFor struct {
	title    *core.Title
	copy     keep.ImportCopy
	loose    bool // ImportWant.Loose
	refusals keep.Refusals
	untold   untold // what is not clear of its NZBs
}

// findCopy goes the ways there are to a file, the surest first: its torrent's hash, the
// paths that name it in its torrent's folder, and the name of its release. A name only
// says where to look, so the file has to have the very size. If two torrents fit, or one
// does and of another nobody can tell, neither is taken.
func (f *Finder) findCopy(ctx context.Context, out *foundCopies, t *core.Title, c keep.ImportCopy, now time.Time) error {
	p := out.pass
	var ways [][]string
	hashed := torrentHash(c.Hash)
	if hashed {
		ways = append(ways, []string{c.Hash})
	}
	byName := c.Size > 0 && (c.Name != "" || len(c.From) > 0)
	if byName {
		for _, from := range c.From {
			ways = append(ways, f.nearest(from))
		}
		ways = append(ways, f.named(c.Name))
	}
	for i, hashes := range ways {
		p.size, p.named = c.Size, i > 0 || !hashed
		before := p.untold.torrent
		var fits []decision
		for _, hash := range hashes {
			d, ok, err := f.fits(ctx, out, t, hash, c.Name, now)
			if err != nil {
				return err
			}
			if ok {
				fits = append(fits, d)
			}
		}
		if len(fits) == 1 && (!p.named || p.untold.torrent == before) {
			out.copies[t.Key] = fits[0]
		}
		if len(fits) > 0 {
			return nil
		}
	}
	for _, a := range p.accounts {
		if a.Err != nil && (hashed || byName) {
			p.untold.note(a, nil)
		}
	}
	for _, n := range f.names {
		if n.Err != nil && byName {
			p.untold.account(n.ProviderID, n.Err) // it can be there under such a name
		}
	}
	return nil
}

// nearest are the torrents under the first name of a path, from the file up, that an
// account lists.
func (f *Finder) nearest(from string) []string {
	for _, name := range keep.PathNames(from) {
		if out := f.named(name); len(out) > 0 {
			return out
		}
	}
	return nil
}

// named are the torrents that an account lists under a name; none if they are too many to
// be told apart.
func (f *Finder) named(name string) (out []string) {
	for _, n := range f.names {
		for _, hash := range n.Hashes[debrid.KeepNameKey(name)] {
			if !slices.Contains(out, hash) {
				out = append(out, hash)
			}
		}
	}
	if len(out) > maxNamed {
		return nil
	}
	return out
}

// fits looks whether the torrent hash has t's file on an account, by the proof a season's
// torrent is bound by.
func (f *Finder) fits(ctx context.Context, out *foundCopies, t *core.Title, hash, name string, now time.Time) (decision, bool, error) {
	p := out.pass
	r := core.Release{ID: "arr-torrent-" + hash, Protocol: core.ProtocolTorrent, InfoHash: hash, MagnetURL: newznab.BareMagnet(hash)}
	switch e, err := p.Vault.Entry(ctx, vault.TorrentKey(hash)); {
	case err == nil && e.Health == vault.HealthDead:
		return decision{}, false, nil
	case err == nil:
		r = vault.ReleaseFor(e)
		r.Private = e.Private
	case !errors.Is(err, vault.ErrNotFound):
		return decision{}, false, err
	}
	p.renamed = nil
	if r.Name == "" { // else it is known here by that one
		row := r
		p.renamed = func(r core.Release, files []debrid.KeepFile) (core.Release, bool, error) {
			row.Name = cmp.Or(foundName(name, f.called[hash], files), hash)
			if row.Name == r.Name {
				return r, true, nil
			}
			return f.known(ctx, p, t, row)
		}
		r.Name = cmp.Or(foundName(name, f.called[hash], nil), hash)
	}
	r, ok, err := f.known(ctx, p, t, r)
	if err != nil {
		p.untold.torrent = errors.Join(p.untold.torrent, err)
	}
	if err != nil || !ok {
		return decision{}, false, ctx.Err()
	}
	b := probes{prefix: sha256.New()}
	b.candidate(r, p)
	out.hold(p.Vault, string(vault.TorrentKey(hash)))
	d, why, err := p.torrent(ctx, t, r, &b, now)
	if err == nil && (b.exhausted || b.invalid) {
		err = core.ErrSourceUnavailable // it did not get to an answer
	}
	if err != nil {
		return decision{}, false, err
	}
	d.binding.ReleaseID = d.hold.ReleaseID
	return d, why == "matched", nil
}

// known is Known without what a person refuses the title.
func (f *Finder) known(ctx context.Context, p *pass, t *core.Title, r core.Release) (core.Release, bool, error) {
	r, ok, err := f.Known(ctx, t, r)
	return r, ok && !p.refusals.Covers(0, t.Key, r, time.Time{}), err
}

// renamer gives a release the name that its files bear out (foundName). It says whether the
// title still takes it.
type renamer = func(core.Release, []debrid.KeepFile) (core.Release, bool, error)

// foundName is what a torrent that was found is called: by server, which is what the server
// knows its release by, if that says a quality, else by its own name, that its account lists
// or that its files have. If the other one alone says a quality that is taken. The name of a
// single episode is never one of a torrent with more. "" if there is none.
func foundName(server, own string, files []debrid.KeepFile) string {
	own = cmp.Or(own, filesName(files))
	single := func(name string) bool { return !keep.SeveralEpisodes(name) }
	says := func(name string) bool {
		in := releaseparse.Parse(name)
		return in.Source != core.SourceUnknown && core.ReleaseQualityName(in, in.Height) != ""
	}
	in := releaseparse.Parse(own)
	numbered := len(in.Seasons)+len(in.Episodes)+len(in.AbsoluteEpisodes) > 0
	switch {
	case server == "" || single(server) && !single(own) && (numbered || episodesOf(files) > 1):
		return own
	case own == "", says(server) && (!says(own) || single(server) || !single(own)):
		return server
	}
	return own
}

// filesName is the name that the files of a torrent give it: the folder that all are in, or
// the only video. Of two the one that says more is taken.
func filesName(files []debrid.KeepFile) string {
	folder, video, videos := "", "", 0
	for i, f := range files {
		dir, _, ok := strings.Cut(strings.Trim(f.Path, "/"), "/")
		if !ok || i > 0 && dir != folder {
			dir = ""
		}
		if folder = dir; isVideo(f) {
			video, videos = strings.TrimSuffix(path.Base(f.Path), path.Ext(f.Path)), videos+1
		}
	}
	if in := releaseparse.Parse(folder); videos == 1 && (folder == "" || in.Height == 0 || in.Source == core.SourceUnknown) {
		return video
	}
	return folder
}

func isVideo(f debrid.KeepFile) bool {
	return nzb.IsVideoExt(strings.TrimPrefix(path.Ext(f.Path), "."))
}

// episodesOf is how many episodes the names of the files tell of.
func episodesOf(files []debrid.KeepFile) int {
	said := map[string]bool{}
	for _, f := range files {
		in := releaseparse.Parse(path.Base(f.Path))
		if n := append(in.Episodes, in.AbsoluteEpisodes...); len(n) > 0 && isVideo(f) {
			said[fmt.Sprint(in.Seasons, n)] = true
		}
	}
	return len(said)
}

// foundCopies is what a Finder found, for as long as it is not closed.
type foundCopies struct {
	pass   *pass
	copies map[core.RatingKey]decision
	held   map[string]bool
	leave  []func()
	// unclear is what could not be told of single torrents that titles which were not
	// found may have.
	unclear error
}

func (f *foundCopies) Unclear() error { return f.unclear }

// hold keeps a record from being cleaned up before a title is bound to it.
func (f *foundCopies) hold(v vault.Store, key string) {
	if f.held[key] {
		return
	}
	if f.held == nil {
		f.held = map[string]bool{}
	}
	f.held[key] = true
	f.leave = append(f.leave, vault.Hold(v, key))
}

func (f *foundCopies) Close() {
	for _, leave := range f.leave {
		leave()
	}
	f.leave = nil
}

func (f *foundCopies) Has(title core.RatingKey) bool { return len(f.copies[title].routes) > 0 }

// Bindings are the copies of these titles, a torrent or an NZB at a time and keep.BindMost titles
// at most.
func (f *foundCopies) Bindings(ctx context.Context, titles []core.RatingKey) ([]keep.ImportBinding, error) {
	p := f.pass
	by := map[string][]core.RatingKey{}
	var order []string
	for _, title := range titles {
		if !f.Has(title) {
			continue
		}
		hash := f.copies[title].hold.ContentKey
		if by[hash] == nil {
			order = append(order, hash)
		}
		by[hash] = append(by[hash], title)
	}
	var out []keep.ImportBinding
	for _, hash := range order {
		for part := range slices.Chunk(by[hash], keep.BindMost) {
			first := f.copies[part[0]]
			var routes []keep.Route
			gone := map[string]bool{} // or about to be, by its provider and id
			for _, title := range part {
				for _, r := range f.copies[title].routes {
					at := r.ProviderID + " " + r.ItemID
					if _, asked := gone[at]; asked {
						continue
					}
					started := false
					if r.ProviderID != keep.UsenetProvider {
						var err error
						if started, err = p.RemovalStarted(ctx, credential(p.accounts, r.ProviderID), r.ItemID, hash); err != nil {
							return nil, err
						}
					}
					if gone[at] = started; !started {
						routes = append(routes, r)
					}
				}
			}
			fills := make([]keep.Fill, len(part))
			files := make([]*keep.Binding, len(part))
			for i, title := range part {
				d := f.copies[title]
				on := slices.IndexFunc(d.routes, func(r keep.Route) bool { return !gone[r.ProviderID+" "+r.ItemID] })
				if on < 0 {
					return nil, keep.ErrStale
				}
				row := core.Release{ID: d.binding.ReleaseID, Name: d.hold.Name, InfoHash: hash, Protocol: core.ProtocolTorrent}
				if ofNZB(first) {
					row.InfoHash, row.ContentID, row.Protocol = "", hash, core.ProtocolUsenet
				}
				fills[i] = keep.Fill{Vacancy: keep.Vacancy{TitleKey: title}, Binding: d.binding, Route: d.routes[on], Allowed: func() bool { return p.Bars == nil || !p.Bars(title, row) }}
				files[i] = &fills[i].Binding
			}
			check := first.publicationCheck(p.accounts)
			if ofNZB(first) {
				check = func() error { return nil } // it is on no account
			}
			if !keep.Verify(ctx, p.Vault, vault.Key(first.hold.VaultKey), files...) || !p.privacyHolds(ctx, first) {
				return nil, keep.ErrStale
			}
			out = append(out, keep.ImportBinding{Hold: first.hold, Routes: routes, Fills: fills, Check: check})
		}
	}
	return out, nil
}

func credential(accounts []debrid.KeepInventory, provider string) string {
	for _, a := range accounts {
		if a.ProviderID == provider {
			return a.CredentialFP
		}
	}
	return ""
}

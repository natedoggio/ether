package app

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/vault"
)

// keepUsenet is how Keep gets a copy from Usenet here. Without providers (keepSet)
// it gets none.
func (a *App) keepUsenet() *match.Usenet {
	if a.indexers == nil || a.engine == nil {
		return nil
	}
	return &match.Usenet{
		Set: a.keepSet, Known: a.keptNZBsKnown, SeasonsKnown: a.seasonNZBsKnown, TitlesKnown: a.titleNZBsKnown, Playing: a.usenetPlays,
		SameQuality: a.resolver.KeepSameQuality,
		Names:       a.indexers.KeepNames, Stored: a.indexers.StoredNZB, StoredAll: a.indexers.StoredNZBs, Fetch: a.indexers.FetchForKeep, End: a.indexers.KeepFetchEnd, Later: a.keepLater,
		Layout: a.keepLayout, Check: a.keepCheck, Look: a.keepLook, Turn: a.keepNZBTurn, Serves: a.fetcher.AnyProviderServes, Find: a.keepFind,
	}
}

// keepLater is KeepLater for the indexers' releases; the library's need no address.
func (a *App) keepLater(r core.Release) (core.Release, bool) {
	if vault.KeyOf(r) != "" {
		return r, true
	}
	return a.indexers.KeepLater(r)
}

// keptLater is keepLater while NZBs are kept, else nil.
func (a *App) keptLater() func(core.Release) (core.Release, bool) {
	if a.keepSet() == "" {
		return nil
	}
	return a.keepLater
}

// keepCheck asks for every article of m. No provider that answers has to be
// asked for what another on its backbone lacks: this only decides whether the
// release is taken.
func (a *App) keepCheck(ctx context.Context, rec *vault.Record, m vault.Member) (core.CopyResult, error) {
	got, err := a.engine.CheckMember(ctx, rec, stream.MemberCheck{Member: m, Whole: true, Playing: a.usenetPlays})
	if errors.Is(err, stream.ErrNoSavedLayout) {
		err = errors.Join(core.ErrNotMediaFile, err)
	}
	return core.CopyResult{Verdict: got.Verdict, Asked: got.Asked, Damaged: got.Damaged, Why: got.Why, Providers: got.Providers}, err
}

// keepLook asks for a file that is kept already. Where that can end with the copy
// lost, every provider is asked for what one of them lacks.
func (a *App) keepLook(ctx context.Context, rec *vault.Record, ask match.NZBAsk) (out match.NZBAnswer, err error) {
	check := stream.MemberCheck{Member: ask.Member, Whole: ask.Whole, Few: ask.Few, Round: ask.Round, EveryProvider: ask.Whole || ask.Few, Playing: ask.Yield}
	if f := ask.First; f != nil {
		check.First = &stream.MissingArticle{File: f.File, Part: f.Part, ID: f.ID}
	}
	got, err := a.engine.CheckMember(ctx, rec, check)
	if errors.Is(err, stream.ErrNoSavedLayout) {
		err = errors.Join(core.ErrNotMediaFile, err)
	}
	out.CopyResult = core.CopyResult{Verdict: got.Verdict, Asked: got.Asked, Damaged: got.Damaged, Why: got.Why, Providers: got.Providers}
	if m := got.Missing; m != nil {
		out.Article = &keep.NZBArticle{File: m.File, Part: m.Part, ID: m.ID}
	}
	return out, err
}

// keepSet is the set of providers whose copies Keep looks after, "" for none.
func (a *App) keepSet() string { return a.fetcher.ProviderSet() }

// somebodyPlays reports whether somebody watches something here, wherever it comes from, or
// presses Play. No old copy is removed meanwhile.
func (a *App) somebodyPlays() bool { return a.activeSessionCount() > 0 || a.resolver.PlayStarts() }

// usenetPlays is the one question before each thing Keep asks of the Usenet providers: does
// somebody watch something here that comes from them, or presses Play. A play from a debrid
// account, of a local file or of live TV needs none of their connections. One whose source
// is not known counts, and so does what the engine reads ahead for without a viewer of its
// own (a channel's film).
func (a *App) usenetPlays() bool {
	if a.resolver.PlayStarts() || a.engine != nil && a.engine.Playing() {
		return true
	}
	from := map[string]bool{} // each play, and whether it is from Usenet
	a.eachActiveStream(func(id string, s *core.PlaySession) {
		if id == "" {
			id = fmt.Sprintf("%p", s) // each is a play of its own
		}
		switch {
		case s.LiveChannel != nil:
			from[id] = false
		case s.Resolution != nil:
			from[id] = s.Resolution.Release.Protocol == core.ProtocolUsenet
		default: // an encoder, whose play says it
			if _, known := from[id]; !known {
				from[id] = true
			}
		}
	})
	for _, usenet := range from {
		if usenet {
			return true
		}
	}
	return false
}

// nzbNotes are the stored NZBs of which this server learned something that may
// matter to a kept title. Whoever learns it does not wait; a note lost with the server is
// made good by the next look.
type nzbNotes struct {
	mu   sync.Mutex
	of   map[vault.Key]nzbNote
	more chan struct{}
}

// nzbNote is what a play missed: an article, or something of files. Empty when the
// record itself changed.
type nzbNote struct {
	article string
	files   []string
}

// nzbNotesMost bounds the notes that wait.
const nzbNotesMost = 1000

func newNZBNotes() *nzbNotes {
	return &nzbNotes{of: map[vault.Key]nzbNote{}, more: make(chan struct{}, 1)}
}

func (n *nzbNotes) add(key vault.Key, note nzbNote) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	was, noted := n.of[key]
	if !noted && len(n.of) >= nzbNotesMost {
		return
	}
	was.article = cmp.Or(note.article, was.article)
	for _, file := range note.files {
		if !slices.Contains(was.files, file) {
			was.files = append(was.files, file)
		}
	}
	n.of[key] = was
	select {
	case n.more <- struct{}{}:
	default:
	}
}

func (n *nzbNotes) take() (key vault.Key, note nzbNote, ok bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for key, note = range n.of {
		delete(n.of, key)
		return key, note, true
	}
	return "", nzbNote{}, false
}

// noteNZB is told of a stored NZB on this server.
func (a *App) noteNZB(key vault.Key, note nzbNote) {
	if a.keepOn() && a.keepSet() != "" {
		a.keepNZBNotes.add(key, note)
	}
}

// keptMissing is told of a file of a stored NZB that a play could not read.
func (a *App) keptMissing(h keep.Held) {
	a.noteNZB(vault.Key(h.VaultKey), nzbNote{files: []string{h.FilePath}})
}

// keptNZBNotes returns the loop that has the kept files looked at that the notes
// are of; nil where no store was built.
func (a *App) keptNZBNotes() func(context.Context) {
	n, s := a.keepNZBNotes, a.keepRunner.Store
	if n == nil || s == nil {
		return nil
	}
	return func(ctx context.Context) {
		for {
			select {
			case <-ctx.Done():
				return
			case <-n.more:
			}
			for key, note, ok := n.take(); ok && ctx.Err() == nil; key, note, ok = n.take() {
				if err := a.lookAtNZB(ctx, s, key, note); err != nil && ctx.Err() == nil {
					a.log.Warn("Could not note what happened to a kept NZB", "err", err)
				}
			}
		}
	}
}

func (a *App) lookAtNZB(ctx context.Context, s *keep.Store, key vault.Key, note nzbNote) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	files, err := s.KeptNZB(ctx, key)
	if err != nil || len(files) == 0 {
		return err
	}
	if len(note.files) > 0 {
		if _, err := s.MissedArticle(ctx, key, nil, note.files); err != nil {
			return err
		}
	}
	if note.article != "" {
		rec, _, err := vault.ReadRecordFrame(ctx, a.vault, key)
		if err != nil {
			return err
		}
		missing := stream.MissingArticle{ID: note.article}
		files = slices.DeleteFunc(files, func(file string) bool {
			if rec.Layout == nil {
				return true
			}
			i := slices.IndexFunc(rec.Layout.Members, func(m vault.Member) bool { return m.Name == file })
			if i < 0 {
				return true // it is looked at because the record does not name it
			}
			needs, err := stream.MemberNeeds(rec, rec.Layout.Members[i], missing)
			return err != nil || !needs
		})
		if _, err := s.MissedArticle(ctx, key, &keep.NZBArticle{ID: note.article}, files); err != nil {
			return err
		}
	}
	_, err = s.RecordChanged(ctx, key)
	return err
}

// keepLayout learns which files a stored posting has, first the one that would play
// for r, or file where that is known already.
func (a *App) keepLayout(ctx context.Context, rec *vault.Record, r core.Release, file string, yield func() bool) (*vault.Layout, string, error) {
	pack := r.UsenetEpisodePack() && r.Target != nil && r.Target.Episode > 0
	var target []byte
	if file != "" {
		pack = false
		target, _ = rec.NamedNZB(file)
	} else if pack {
		var err error
		if target, err = debrid.PackEpisodeNZB(rec.XML, r); err != nil {
			return nil, layoutSays(err, pack), err
		}
		if bytes.Equal(target, rec.XML) {
			target = nil // one playable unit stays whole
		}
	}
	l, err := a.engine.LearnLayout(ctx, wantedRecord(rec, r.Target, !r.Info.FullSeason), target, yield)
	said := ""
	if err != nil && ctx.Err() == nil {
		// Reading takes the "no" of the providers that answer.
		if said = layoutSays(err, pack); said == keep.NZBIncomplete && !a.fetcher.EveryProviderServes() {
			said = ""
		}
	}
	return l, said, err
}

// keepFind looks for videos of these sizes in a posting (match.Usenet.Find). An error says that the
// providers did not tell, or not all of them.
func (a *App) keepFind(ctx context.Context, rec *vault.Record, sizes []int64) (out []match.NZBVideo, _ error) {
	if !core.IsBackgroundCheck(ctx) {
		ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	}
	found, err := a.engine.FindPosted(ctx, "posting/"+string(rec.Key), rec.XML, sizes)
	if missing := errors.Is(err, core.ErrArticleMissing); err != nil && (missing && !a.fetcher.EveryProviderServes() || !missing && !stream.IsRejection(err)) {
		return nil, err
	}
	for _, v := range found {
		out = append(out, match.NZBVideo{Post: v.Post + 1, Member: v.Member, Name: v.Name, In: v.In, Size: v.Size})
	}
	return out, nil
}

// layoutSays is what a posting without a layout is to the title it was read
// for, "" when the error says nothing of the posting.
func layoutSays(err error, pack bool) string {
	switch {
	case errors.Is(err, core.ErrArticleMissing), errors.Is(err, stream.ErrIncomplete), errors.Is(err, archive.ErrMissingVolume):
		return keep.NZBIncomplete
	case errors.Is(err, core.ErrWrongContent), errors.Is(err, core.ErrNotAvailable), pack && errors.Is(err, stream.ErrNoPlayableFile):
		return keep.NZBWrongFile
	case stream.IsRejection(err), errors.Is(err, stream.ErrNoSavedLayout), errors.Is(err, core.ErrNotMediaFile):
		return keep.NZBNotMedia
	}
	return ""
}

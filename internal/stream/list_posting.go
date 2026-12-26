package stream

import (
	"context"
	"errors"
	"io"
	"strconv"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

const (
	// postingReads is how many files of a posting FindPosted looks into at most.
	postingReads = 200
	// postingBlind is how many of them in a row may bring nothing new.
	postingBlind = 10
)

// PostedVideo is a video of a posting, with the size that a header states for the whole file: that
// of the posted file, or of its entry in the archive. What the NZB or an index for repair says is
// none, nor what a play has reckoned from articles.
type PostedVideo struct {
	Post   int    // the index of a file of the NZB that it is in
	Member string // what it is called in the archive In
	In     string
	Name   string
	Size   int64
}

// FindPosted looks in a posting for videos of these sizes, until it has one of each. For the usual
// film that takes one article: each volume of a RAR archive says of the file that runs through it
// what that is called and how large it is in all, so it does not matter which one is the first, and
// the volumes that the file goes on in are passed over. What nobody can read, or a name that is
// hidden in more files than it looks into, is not found. It is behind all others. An error is that
// Usenet did not say; it can be core.ErrArticleMissing beside what was found.
func (e *Engine) FindPosted(ctx context.Context, id string, data []byte, sizes []int64) ([]PostedVideo, error) {
	ctx, leave, err := e.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	rel, err := e.acquire(data, id)
	if err != nil {
		return nil, err
	}
	defer e.release(rel)
	ctx = context.WithValue(core.WithStreamKey(ctx, rel), archiveListWorkKey{}, true)
	p := posting{b: &builder{e: e, rel: rel, prio: core.PriorityPrefetch, fo: fetchOpts{cacheID: id, layoutProbe: true, noRepair: true}, budget: new(atomic.Int64)},
		wanted: map[int64]bool{}, left: map[int64]bool{}, seen: map[string]bool{}}
	p.b.rarSpeculativeLeft = archiveListParallelCeilingFactor * archiveListMaxBytes
	for _, size := range sizes {
		p.wanted[size], p.left[size] = true, true
	}
	rel.infoMu.RLock()
	sets := rel.archivePlanLocked().sets
	var videos, hidden []*postedFile
	for _, pf := range rel.files {
		switch pf.file.Info.Kind {
		case nzb.KindVideo:
			videos = append(videos, pf)
		case nzb.KindUnknown:
			hidden = append(hidden, pf)
		}
	}
	rel.infoMu.RUnlock()
	for _, pf := range videos {
		if _, size, err := p.head(ctx, pf); err != nil {
			return nil, err
		} else if size > 0 {
			p.add(PostedVideo{Post: pf.idx, Name: rel.stableFileName(pf), Size: size})
		}
	}
	for _, set := range sets {
		if err := p.walk(ctx, set.files, set.files); err != nil {
			return nil, err
		}
	}
	if err := p.walk(ctx, hidden, nil); err != nil {
		return nil, err
	}
	if len(p.left) == 0 {
		p.gone = nil
	}
	return p.found, p.gone
}

type posting struct {
	b            *builder
	wanted, left map[int64]bool  // sizes; left are those that nothing has yet
	seen         map[string]bool // the entries of archives, by name and size
	names        int             // how much was found out
	found        []PostedVideo
	reads        int
	gone         error // an article that is not there
}

func (p *posting) add(v PostedVideo) {
	if p.wanted[v.Size] {
		p.found = append(p.found, v)
		delete(p.left, v.Size)
	}
}

// head is the first article of pf, nil if there is none, or nothing more to look for. size is the
// one that its header states for all of pf, 0 if it states none.
func (p *posting) head(ctx context.Context, pf *postedFile) (data []byte, size int64, _ error) {
	if len(p.left) == 0 || p.reads == postingReads || pf.msgID(0) == "" {
		return nil, 0, ctx.Err()
	}
	p.reads++
	seg, err := p.b.e.segment(ctx, p.b.rel, pf, 0, p.b.prio, p.b.fo)
	if err != nil || seg.begin != 0 {
		return nil, 0, p.told(err)
	}
	if seg.rangeExact {
		size = seg.fileSize
	}
	return seg.data, size, nil
}

// told is err without what will not be another answer the next time.
func (p *posting) told(err error) error {
	switch {
	case errors.Is(err, core.ErrArticleMissing):
		p.gone = err
	case err != nil && !IsRejection(err) && !errors.Is(err, archive.ErrUnsupported) && !errors.Is(err, archive.ErrNotArchive) && !errors.Is(err, errArchiveListBudget):
		return err
	}
	return nil
}

// walk looks into files, which lie in the order of the NZB. set are the volumes of the one archive
// that they are, nil if nobody knows what they are.
func (p *posting) walk(ctx context.Context, files, set []*postedFile) error {
	for i, blind := 0, 0; i < len(files) && len(p.left) > 0 && blind < postingBlind; i++ {
		pf, known := files[i], p.names
		head, size, err := p.head(ctx, pf)
		if err != nil {
			return err
		}
		p.b.budget.Store(archiveListMaxBytes)
		wrap := func(r io.ReaderAt) io.ReaderAt { return budgetReaderAt{r: r, remaining: p.b.budget} }
		in := p.b.rel.stableFileName(pf)
		member := func(name string, size int64) {
			key := name + "/" + strconv.FormatInt(size, 10)
			if p.seen[key] {
				return
			}
			p.seen[key] = true
			if p.names++; nzb.Classify(name).Kind == nzb.KindVideo {
				p.add(PostedVideo{Post: pf.idx, Member: name, In: in, Name: name, Size: size})
			}
		}
		switch ext := sniffVideoExt(head); {
		case isRARFormat(archive.Detect(head)):
			v, err := archive.ReadRARVolume(wrap(p.b.reader(ctx, pf)), pf.Size(), p.b.rarOptionsFor(ctx, pf, archiveListMaxMembers))
			if err != nil {
				if err := p.told(err); err != nil {
					return err
				}
				break
			}
			for _, f := range v.Files {
				if !f.Dir {
					member(f.Name, f.UnpackedSize)
				}
			}
			if n := len(v.Files) - 1; n >= 0 && v.Files[n].SplitAfter && !v.Files[n].SplitBefore && v.Files[n].Stored {
				i += int(max(v.Files[n].UnpackedSize-v.Files[n].PackedSize-1, 0) / max(pf.Size(), 1)) // to where it ends
			}
		case archive.Detect(head) != archive.FormatUnknown || looksLikeZIP(head):
			vols := set
			if vols == nil {
				vols = files[i : i+1]
			}
			members, err := p.b.listArchiveSetMembers(ctx, vols, wrap) // from the list at its end
			if err := p.told(err); err != nil {
				return err
			}
			for _, m := range members {
				member(m.Path, m.Size)
			}
			if set != nil {
				return nil
			}
		case ext != "" && size > 0:
			p.names++
			p.add(PostedVideo{Post: pf.idx, Name: in + "." + ext, Size: size})
		}
		if blind++; p.names > known {
			blind = 0
		}
	}
	return nil
}

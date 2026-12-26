package match

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// NZBAsk says how to look at a file of a kept NZB (stream.MemberCheck).
type NZBAsk struct {
	Member vault.Member
	// Whole asks each provider for every article, Few each for three. Without
	// either it is the sample that a play begins with, moved on by Round.
	Whole, Few bool
	Round      int
	First      *keep.NZBArticle // asked for before the others, by body
	Yield      func() bool      // once it reports true nothing more is asked
}

// NZBAnswer is what the providers said. Article is the one that is missing.
type NZBAnswer struct {
	core.CopyResult
	Article *keep.NZBArticle
}

// NZBTurn lets one check of an NZB run at a time. Choosing a copy goes first: a
// check of one that is kept gives way and is made again later.
type NZBTurn struct {
	slot  chan struct{}
	wants atomic.Int32
}

func NewNZBTurn() *NZBTurn { return &NZBTurn{slot: make(chan struct{}, 1)} }

func (t *NZBTurn) take(ctx context.Context) (done func(), err error) {
	if t == nil {
		return func() {}, nil
	}
	select {
	case t.slot <- struct{}{}:
		return func() { <-t.slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *NZBTurn) choose(ctx context.Context) (done func(), err error) {
	if t != nil {
		t.wants.Add(1)
		defer t.wants.Add(-1)
	}
	return t.take(ctx)
}

func (t *NZBTurn) wanted() bool { return t != nil && t.wants.Load() > 0 }

// postedAt is when the post of an NZB was made, which was stored at stored: once its last file
// was, zero if the NZB does not say. What is dated later than it was stored says nothing,
// whenever that is asked: the time does not move.
func postedAt(rec *vault.Record, stored time.Time) (at time.Time) {
	for _, f := range rec.NZB.Files {
		if f != nil && f.Date.After(at) && !f.Date.After(stored) {
			at = f.Date
		}
	}
	return at
}

const (
	// controlPosts is how many other posts are asked for when one lacks an article.
	controlPosts = 5
	// nzbLookTime bounds one look at a kept NZB, the control included.
	nzbLookTime = 5 * time.Minute
)

// errGaveWay ends a look because somebody plays or a copy is being chosen.
var errGaveWay = errors.New("keep: the check of a kept NZB gives way")

// CheckNZB looks at c, a file of a kept NZB, on the present set of providers. counts
// is false when that says nothing, because it gave way or the providers changed
// meanwhile: it is made again. What follows is up to the store (WriteNZBCheck).
//
// It asks for the sample a play begins with, and for every article where that is
// not enough: one was missing last time, a play missed one, the sample misses one
// now, the last answer proved nothing, or the file is described otherwise than when it
// was checked.
func (s Sources) CheckNZB(ctx context.Context, c keep.NZBCheck, set string) (r keep.NZBResult, counts bool, err error) {
	u := s.Usenet
	if u == nil || u.Look == nil || set == "" {
		return r, false, nil
	}
	parent := ctx
	ctx, stop := context.WithTimeout(core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep), nzbLookTime)
	defer stop()
	over, err := u.Turn.take(ctx)
	if err != nil {
		return r, false, parent.Err()
	}
	defer over()
	defer vault.Hold(s.Vault, string(c.Key))()
	r, err = s.lookAtNZB(ctx, c, set)
	switch {
	case parent.Err() != nil:
		return r, false, parent.Err()
	case errors.Is(err, errGaveWay) || u.Set() != set:
		return r, false, nil
	case ctx.Err() != nil:
		return keep.NZBResult{Answer: keep.NZBSilent}, true, nil // too slow now
	}
	return r, err == nil, err
}

func (s Sources) lookAtNZB(ctx context.Context, c keep.NZBCheck, set string) (r keep.NZBResult, err error) {
	rec, crc, err := s.readNZB(ctx, c.Key)
	if errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrPayloadMissing) {
		return keep.NZBResult{Answer: keep.NZBUnread}, nil
	} else if err != nil {
		return r, err
	}
	lost := c.Status == keep.RouteGone // already: nothing more follows
	b, ok := keep.ProveNZB(rec, crc, c.Key, c.File)
	if !ok {
		if r.Answer, err = s.learnAgain(ctx, c); err != nil || r.Answer != keep.NZBThere {
			return r, err
		}
		if rec, crc, err = s.readNZB(ctx, c.Key); err != nil {
			return r, err
		}
		if b, ok = keep.ProveNZB(rec, crc, c.Key, c.File); !ok {
			return keep.NZBResult{Answer: keep.NZBUnread}, nil
		}
	}
	entry, err := s.Vault.Entry(ctx, c.Key)
	if err != nil {
		return r, err
	}
	r.Posted = postedAt(rec, entry.Added)
	same := b.DescribedBy(c.Sum)
	if !same || !c.Described {
		r.Proof = &b
	}
	ask := NZBAsk{Member: rec.Layout.Members[slices.IndexFunc(rec.Layout.Members, func(m vault.Member) bool { return m.Name == c.File })],
		Whole: c.State.Whole || lost || c.Second(set) || c.Doubtful() || !same, Round: c.State.Round, First: c.State.Article}
	for {
		var got NZBAnswer
		if r.Answer, got, err = s.askNZB(ctx, rec, ask, set); err != nil {
			return r, err
		}
		r.Whole, r.Article = ask.Whole, got.Article
		if got.Damaged {
			r.Posted = time.Time{} // no time makes it better
		}
		if ask.Whole || r.Answer != keep.NZBGone && (r.Answer != keep.NZBUnsure || c.Set == set) {
			break
		}
		// What the sample misses, or cannot tell on providers it was never found on,
		// every article has to say.
		if ask.Whole = true; got.Article != nil {
			ask.First = got.Article
		}
	}
	if r.Answer != keep.NZBGone || lost {
		return r, nil
	}
	return r, s.control(ctx, c, set, &r)
}

// control tells whether it is this post that lacks an article, or the providers
// that have trouble: it asks each of them for a few articles of other posts
// (keep.Store.NZBControl). If no more than half of those are there, it is trouble, and
// the post counts as missing only when that has lasted (keep.NZBTroubled). Where no
// other post is kept it is taken at its word.
func (s Sources) control(ctx context.Context, c keep.NZBCheck, set string, r *keep.NZBResult) error {
	others, err := s.Store.NZBControl(ctx, c, set, 3*controlPosts) // some may be of no use
	if err != nil {
		return err
	}
	asked, there := 0, 0
	var missing []keep.NZBCheck
	for _, o := range others {
		if asked == controlPosts {
			break
		}
		rec, _, err := s.readNZB(ctx, o.Key)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue // that says nothing of the providers
		}
		i := -1
		if rec.Layout != nil {
			i = slices.IndexFunc(rec.Layout.Members, func(m vault.Member) bool { return m.Name == o.File })
		}
		if i < 0 {
			continue
		}
		answer, _, err := s.askNZB(ctx, rec, NZBAsk{Member: rec.Layout.Members[i], Few: true}, set)
		if err != nil {
			return err
		}
		switch answer {
		case keep.NZBUnsure, keep.NZBUnread:
			continue // so does this
		case keep.NZBThere:
			there++
		case keep.NZBGone:
			missing = append(missing, o)
		}
		asked++
	}
	if asked > 0 && 2*there <= asked {
		r.Answer = keep.NZBTroubled // nobody is to be asked for sooner because of that
	} else {
		r.Missing = missing
	}
	return nil
}

// askNZB asks the providers and says what their answer means.
func (s Sources) askNZB(ctx context.Context, rec *vault.Record, ask NZBAsk, set string) (keep.NZBAnswer, NZBAnswer, error) {
	u := s.Usenet
	ask.Yield = func() bool { return u.Playing() || u.Turn.wanted() }
	if ask.Yield() {
		return 0, NZBAnswer{}, errGaveWay
	}
	got, err := u.Look(ctx, rec, ask)
	switch {
	case ctx.Err() != nil:
		return 0, got, ctx.Err()
	case errors.Is(err, core.ErrNotMediaFile):
		return keep.NZBUnread, got, nil // the stored layout is of no use
	case err != nil:
		return keep.NZBSilent, got, nil
	case got.Providers != "" && got.Providers != set, errors.Is(got.Why, core.ErrPlaybackFirst), got.Verdict == core.CopyUnclear && ask.Yield():
		return 0, got, errGaveWay
	case got.Verdict == core.CopyOK:
		return keep.NZBThere, got, nil
	case got.Verdict == core.CopyMissing:
		return keep.NZBGone, got, nil
	case neverTold(got.Why) != "", errors.Is(got.Why, core.ErrCopyClaimsUnread):
		return keep.NZBUnsure, got, nil
	}
	return keep.NZBSilent, got, nil
}

// readNZB reads a stored NZB with the checksum of the record, from another server
// if this one does not have it.
func (s Sources) readNZB(ctx context.Context, key vault.Key) (*vault.Record, int64, error) {
	rec, crc, err := vault.ReadRecordFrame(ctx, s.Vault, key)
	if errors.Is(err, vault.ErrPayloadMissing) {
		if _, err := s.Vault.Get(ctx, key); err != nil {
			return nil, 0, err
		}
		rec, crc, err = vault.ReadRecordFrame(ctx, s.Vault, key)
	}
	if err == nil && rec.NZB == nil {
		err = vault.ErrPayloadMissing
	}
	return rec, crc, err
}

// learnAgain reads which files the stored post of c has, for the title that is
// bound to one that the record does not name any more. NZBThere: it is there, and
// stored. What does not name it is not stored, and says nothing of the post: the file
// was proven in this very one, so the NZB counts as one that cannot be read.
func (s Sources) learnAgain(ctx context.Context, c keep.NZBCheck) (keep.NZBAnswer, error) {
	full, err := s.Vault.Get(ctx, c.Key)
	if err != nil {
		return 0, err
	}
	rel := core.Release{Protocol: core.ProtocolUsenet, ID: string(c.Key), Name: c.Name, Info: releaseparse.Parse(c.Name)}
	if c.Story.Episode > 0 {
		rel.Target = &core.ReleaseTarget{Season: c.Story.Season, Episode: c.Story.Episode, AbsoluteEpisode: c.Story.Absolute, PackID: string(c.Key)}
	}
	yield := func() bool { return s.Usenet.Playing() || s.Usenet.Turn.wanted() }
	l, outcome, err := s.Usenet.Layout(ctx, full, rel, c.File, yield)
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case yield() || errors.Is(err, core.ErrPlaybackFirst):
		return 0, errGaveWay
	case outcome != "":
		return keep.NZBUnread, nil
	case err != nil:
		return keep.NZBSilent, nil
	case !slices.ContainsFunc(l.Members, func(m vault.Member) bool { return m.Name == c.File }):
		return keep.NZBUnread, nil
	}
	return keep.NZBThere, s.Vault.SetLayout(ctx, c.Key, *l)
}

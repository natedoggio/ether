package resolver

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A title that is kept in several versions has its sources asked once in a round, for all
// versions that are to be searched for then. What they answered is kept in memory as it
// came, and the version that comes next ranks it for itself: by its own profile and sources,
// and by the blocks and pins there are by then. It goes without a source only if it may use
// that itself. After a restart, or once the title made room for others, there is no such
// answer, and the version asks for itself as a title in one version does.

const (
	// keepRoundTime is how long an answer serves the other versions of its title.
	keepRoundTime = time.Hour
	// keepRoundsMost is how many titles have one. The versions of a title follow each other,
	// so the last few are enough. A thousand releases take about 3 MB, and all of them have
	// keepRoundsRows at most; the last title stays whatever it has, for its versions are next.
	keepRoundsMost = 8
	keepRoundsRows = 10_000
)

// keepRound is what the sources had for a title.
type keepRound struct {
	title      core.RatingKey
	at         time.Time
	search     core.SearchRequest // its Sources are all that were asked
	rows       []core.Release
	private    []string // core.PrivateHashes
	answers    *core.SourceAnswers
	coverage   *core.SearchCoverage
	gather     *core.SearchGather
	incomplete error
	usenet     bool // its NZBs were kept too
	// pressed is when somebody had pressed for each version that it was made for: it is the
	// answer to that press also if it was asked at the same instant.
	pressed map[core.KeepAsker]time.Time
}

// keepRounds are those of the last titles, the oldest first. They are no setting's: every
// change of the settings drops them (Service.UpdateConfig).
type keepRounds struct {
	mu   sync.Mutex
	last []*keepRound
	gen  int // changes of the settings
	// sweep is the one timer, which empties the memory an hour after the last was put there:
	// before that whoever asks leaves out what is too old. It runs only while there is any.
	sweep  *time.Timer
	closed bool
}

// drops takes those out that out names.
func (k *keepRounds) drops(out func(*keepRound) bool) {
	k.last = slices.DeleteFunc(k.last, out)
	if len(k.last) == 0 && k.sweep != nil {
		k.sweep.Stop()
		k.sweep = nil
	}
}

func (k *keepRounds) of(title core.RatingKey, now time.Time) (r *keepRound, gen int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.drops(func(r *keepRound) bool { return !now.Before(r.at.Add(keepRoundTime)) })
	if i := slices.IndexFunc(k.last, func(r *keepRound) bool { return r.title == title }); i >= 0 {
		r = k.last[i]
	}
	return r, k.gen
}

// are reports whether the settings are those of gen still.
func (k *keepRounds) are(gen int) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return gen == k.gen && !k.closed
}

func (k *keepRounds) put(r *keepRound, gen int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if gen != k.gen || k.closed {
		return
	}
	k.last = append(slices.DeleteFunc(k.last, func(o *keepRound) bool { return o.title == r.title }), r)
	rows := 0
	for _, o := range k.last {
		rows += len(o.rows)
	}
	for len(k.last) > 1 && (len(k.last) > keepRoundsMost || rows > keepRoundsRows) {
		rows -= len(k.last[0].rows)
		k.last = slices.Delete(k.last, 0, 1)
	}
	if k.sweep != nil {
		k.sweep.Stop()
	}
	var sweep *time.Timer
	sweep = time.AfterFunc(keepRoundTime, func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.sweep == sweep {
			k.drops(func(*keepRound) bool { return true })
		}
	})
	k.sweep = sweep
}

// drop empties the memory: the settings are not what they were.
func (k *keepRounds) drop() { k.end(false) }

// close is drop for good.
func (k *keepRounds) close() { k.end(true) }

func (k *keepRounds) end(closed bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gen++
	k.closed = k.closed || closed
	k.drops(func(*keepRound) bool { return true })
}

// roundCovers reports whether r answers search: all that this may ask was asked, for the same.
func (s *Service) roundCovers(r *keepRound, search core.SearchRequest) bool {
	if r == nil || s.keepsNZBs() && !r.usenet || !r.search.Sources.AsksAllOf(search.Sources) {
		return false
	}
	asked := r.search
	asked.Sources, search.Sources = nil, nil
	return reflect.DeepEqual(asked, search)
}

// roundServes reports whether r is the answer for the version of q. It has to have begun after
// a person pressed for that, or because of it, and nothing that this goes without can be asked by now.
// Whoever a person waits for has none of a round that left one of its sources out to spare it
// for people (core.SourceAnswers.SparedFor).
func (s *Service) roundServes(r *keepRound, q core.KeepRound, search core.SearchRequest, list bool) bool {
	if !s.roundIsFor(r, search, list) {
		return false
	}
	if at, ok := r.pressed[q.KeepAsker]; !q.Since.Before(r.at) && !(ok && at.Equal(q.Since)) {
		return false
	}
	own := search.Sources
	if s.missingOf(r, own) == nil {
		return true
	}
	var at time.Time
	if r.answers != nil { // nil: there was nobody to ask
		at, _ = r.answers.For(own).Again()
	}
	if at.IsZero() {
		at = r.at.Add(nobodyFor)
	}
	return q.Now.Before(at)
}

// roundIsFor reports whether r answers search for a version that a person waits for, or that
// only a list does.
func (s *Service) roundIsFor(r *keepRound, search core.SearchRequest, list bool) bool {
	return s.roundCovers(r, search) && (list || !r.answers.SparedFor(search.Sources))
}

// missingOf is what the round went without for a version that may ask those of own: when to
// ask again, and whether anybody answered, is by its own sources.
func (s *Service) missingOf(r *keepRound, own *core.SourcePolicy) error {
	if r.answers != nil && !r.answers.MissingFor(own) {
		return nil
	}
	return s.keepVerdict(r.coverage, r.gather, r.answers.For(own), r.incomplete)
}

// ReviewVersionForKeep is ReviewForKeep for one version of a title that is kept in several, and
// the one place that says whether that is searched for now or goes by an answer that is held.
// If the last round's serves it no source is asked. Else the sources of q.Due are asked with its
// own, unless nobody may be asked now (q.Held), which fails with ErrKeepRoundOver. Each source is
// paid for by whom of these it is asked for: q.Beside only gets along what these have. A title
// whose release a strict pin chooses asks nobody.
func (s *Service) ReviewVersionForKeep(ctx context.Context, t *core.Title, q core.KeepRound) (out core.KeepAnswer, err error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return out, core.ErrNotFound
	}
	sources := s.keepSourcesNow()
	err = s.rankRound(keepLane(ctx), t, q.KeepAsker, &out.KeepReview, func(ctx context.Context, search core.SearchRequest) *keepRound {
		r, gen := s.keepRounds.of(t.Key, q.Now)
		list := core.ListSearch(ctx)
		if s.roundServes(r, q, search, list) {
			return r
		}
		if q.Held {
			return nil
		}
		var all, people []core.KeepAsker
		for _, v := range append([]core.KeepVersion{{KeepAsker: q.KeepAsker, List: list}}, q.Due...) {
			if all = append(all, v.KeepAsker); !v.List {
				people = append(people, v.KeepAsker)
			}
		}
		search.Sources = sources(all...)
		if len(people) > 0 && len(people) < len(all) {
			ctx = core.WithSearchFor(ctx, sources(people...))
		}
		r = s.askRound(ctx, t.Key, q.Now, search)
		r.pressed = map[core.KeepAsker]time.Time{q.KeepAsker: q.Since}
		if out.Asked = true; ctx.Err() == nil {
			defer s.keepRounds.put(r, gen)
			out.Read = s.readRound(r, gen)
			for _, other := range slices.Concat(q.Due, q.Beside) {
				own := search
				own.Sources = sources(other.KeepAsker)
				if _, ok := core.FindProfile(s.qualityCfg().Profiles, other.Profile); ok && s.roundIsFor(r, own, other.List) {
					out.Serves = append(out.Serves, other.KeepAsker)
					r.pressed[other.KeepAsker] = other.Since
				}
			}
		}
		return r
	})
	return out, err
}

// readRound is what the other versions have of the round r, which began with the settings gen.
func (s *Service) readRound(r *keepRound, gen int) func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error) {
	return func(ctx context.Context, t *core.Title, as core.KeepAsker) (review core.KeepReview, err error) {
		if t == nil || t.Key != r.title || core.ExplicitPlay(ctx) {
			return review, core.ErrNotFound
		}
		err = s.rankRound(keepLane(ctx), t, as, &review, func(ctx context.Context, search core.SearchRequest) *keepRound {
			if !s.keepRounds.are(gen) || !s.roundIsFor(r, search, core.ListSearch(ctx)) {
				return nil
			}
			return r
		})
		return review, err
	}
}

// ReviewVersionsForKeep is ReviewForKeep for these versions of a title: the sources are asked
// once, for all of them. It is for a question of its own, at one indexer for example: no round
// answers it, and it is none.
func (s *Service) ReviewVersionsForKeep(ctx context.Context, t *core.Title, of []core.KeepAsker) ([]core.KeepSeasonReview, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	ctx, sources := keepLane(ctx), s.keepSourcesNow()
	var r *keepRound
	out := make([]core.KeepSeasonReview, len(of))
	for i, as := range of {
		out[i].Err = s.rankRound(ctx, t, as, &out[i].KeepReview, func(ctx context.Context, search core.SearchRequest) *keepRound {
			if r == nil {
				search.Sources = sources(of...)
				r = s.askRound(ctx, t.Key, s.now(), search)
			}
			return r
		})
	}
	return out, ctx.Err()
}

// rankRound ranks for a version of t what the sources had for several, which round gives for
// the version's own request.
func (s *Service) rankRound(ctx context.Context, t *core.Title, as core.KeepAsker, review *core.KeepReview, round func(context.Context, core.SearchRequest) *keepRound) (err error) {
	p, ok := core.FindProfile(s.qualityCfg().Profiles, as.Profile)
	if !ok {
		return ErrUnknownProfile
	}
	ctx, own := core.WithSearchCoverage(ctx)
	ctx, gather, _ := core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	rule := s.keepRule(p, as.Version) // before anybody is asked, as the sources of the request
	review.Eligible, err = s.rankForKeep(ctx, t, as, review, s.normalizeSearchResults, nil, func(ctx context.Context, search core.SearchRequest) ([]core.Release, func() error) {
		r := round(ctx, search)
		if r == nil {
			return nil, func() error { return core.ErrKeepRoundOver }
		}
		core.NotePrivateHashes(ctx, r.private)
		if r.answers != nil {
			own := r.answers.For(search.Sources)
			core.NoteSourceRefusals(ctx, own)
			core.NoteSourceAnswers(ctx, own)
		}
		rows := slices.DeleteFunc(slices.Clone(r.rows), func(rel core.Release) bool { return !rule.takes(rel) })
		return rows, func() error {
			return errors.Join(s.missingOf(r, search.Sources), s.keepVerdict(own, gather, nil, nil)) // own: what the title itself lacks
		}
	})
	return s.unjudged(own, err)
}

// askRound asks the sources of search, which are those of one version and of all that are
// due with it. What it misses is noted on none outside: it can be nothing to that version.
func (s *Service) askRound(ctx context.Context, title core.RatingKey, now time.Time, search core.SearchRequest) *keepRound {
	ctx, coverage := core.WithSearchCoverage(core.WithoutSearchCoverage(ctx))
	ctx, gather, _ := core.WithSearchGather(ctx)
	ctx, private := core.WithPrivateHashes(ctx)
	ctx, _ = core.WithSourceAnswers(ctx)
	r := &keepRound{title: title, at: now, search: search, coverage: coverage, gather: gather, usenet: s.keepsNZBs()}
	r.rows, r.answers, r.incomplete = s.askForTitle(ctx, search, coverage, gather)
	r.private = private.Hashes()
	return r
}

package runner

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Seasons is what the leader needs to get kept shows the episodes they miss
// (keep.Seasons). It has a loop of its own beside the jobs': a search and the
// reading of a torrent take up to a minute and a half, the search of a season of many
// hundred episodes up to five, and nobody who presses waits for them. All else that a show
// needs of this loop does.
type Seasons struct {
	// Term makes what a term works with, on the leader's store.
	Term func(*keep.Store) *keep.Seasons
	// Updates makes what keeps the catalogue's knowledge of the kept shows up to
	// date, on the leader's store; nil: nothing does. The loop comes to it when it
	// has nothing else to do.
	Updates func(*keep.Store) *keep.ShowUpdates

	edited atomic.Bool // what a search asks and goes by is another (SearchesChanged), and no loop has been told yet

	mu      sync.Mutex
	sources map[core.KeepAsker][]string // that Keep can ask; nil until they are known
	gained  []core.KeepAsker            // who can ask one more, and no loop has been told yet
	feeds   *signal                     // poked when feeds brought rows (news)
}

func (s *Seasons) news() *signal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.feeds == nil {
		s.feeds = newSignal()
	}
	return s.feeds
}

// SourcesChanged says which sources Keep can ask for each version and profile. When one of
// them can use a source that it could not, the leader has the seasons searched again for
// which it had none to ask. One that was not there before, as after a rename, can use
// nothing new that another one could. The first call only says what there is.
func (r Runner) SourcesChanged(ctx context.Context, sources map[core.KeepAsker][]string) {
	s := r.Seasons
	if s == nil {
		return
	}
	s.mu.Lock()
	before := s.sources
	s.sources = sources
	var gained []core.KeepAsker
	anyone := slices.Concat(slices.Collect(maps.Values(before))...)
	for as, now := range sources {
		could, there := before[as]
		if !there {
			could = anyone
		}
		if before != nil && slices.ContainsFunc(now, func(id string) bool { return !slices.Contains(could, id) }) {
			gained = append(gained, as)
		}
	}
	for _, as := range gained { // each once, however often it is told before somebody takes them
		if !slices.Contains(s.gained, as) {
			s.gained = append(s.gained, as)
		}
	}
	s.mu.Unlock()
	if len(gained) > 0 {
		r.Store.Changed(ctx)
	}
}

// takeGained are those that a loop is to be told of now.
func (s *Seasons) takeGained() []core.KeepAsker {
	s.mu.Lock()
	defer s.mu.Unlock()
	of := s.gained
	s.gained = nil
	return of
}

// anySource reports whether some version has a source to ask, as far as it is known.
func (s *Seasons) anySource() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, of := range s.sources {
		if len(of) > 0 {
			return true
		}
	}
	return s.sources == nil
}

// seasonLoop works for the seasons until ctx ends, and between them for what the
// catalogue knows of their shows (Updates): while there is something to do at
// once, then when the next one is due, a wake comes or a turn of the jobs did
// something (ended). While Keep is off it starts nothing and sleeps until a
// wake, which switching Keep on is. A failure that could be written down holds up its
// season alone, any other is tried again as a turn is. Before it sleeps after some
// work it wakes the turn of the jobs once if there can be lists: how many of their
// titles are kept goes by the seasons in line. A turn that then does nothing wakes
// nobody here.
//
// A season of a list of titles that has its turn (walks) comes before each piece of that
// work, so both take turns.
func (r Runner) seasonLoop(ctx context.Context, store *keep.Store, wake, ended *signal, walks *keep.Walks) {
	term := r.Seasons.Term(store)
	term.Sources = r.Seasons.anySource
	r.Seasons.takeGained() // of a time when another server led, which saw to it
	var updates *keep.ShowUpdates
	if r.Seasons.Updates != nil {
		updates = r.Seasons.Updates(store)
	}
	failed, worked := 0, false
	news := r.Seasons.news()
	_, heard := news.take() // a term begins with what feeds brought lately
	for ctx.Err() == nil {
		// Taken before the work: what changes during it is met by another turn.
		woken, over := wake.next(), ended.next()
		if r.off() {
			r.seams.note("seasons-off")
			select {
			case <-ctx.Done():
			case <-woken:
			}
			continue
		}
		fed, gen := news.take()
		if gen != heard {
			heard = gen
			term.FeedsRead()
		}
		if of := r.Seasons.takeGained(); len(of) > 0 {
			term.SourceAdded(of)
		}
		if r.Seasons.edited.Swap(false) {
			term.SearchesEdited()
		}
		var unwritten error
		if walks != nil {
			searched, err := walks.Season(ctx)
			if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
				report(ctx, err)
				return
			}
			if searched {
				report(ctx, err)
				wake.poke()
			} else {
				unwritten = err // it is tried again
			}
		}
		r.seams.note("seasons")
		did, wait, err := term.Next(ctx)
		err = errors.Join(err, unwritten)
		if !did && updates != nil && ctx.Err() == nil && !errors.Is(err, keep.ErrNotLeader) {
			updated, next, failed := updates.Next(ctx)
			did, err = updated, errors.Join(err, failed)
			if wait <= 0 || next > 0 && next < wait {
				wait = next
			}
		}
		if errors.Is(err, keep.ErrNotLeader) || ctx.Err() != nil {
			report(ctx, err)
			return
		}
		report(ctx, err)
		if did {
			failed, worked = 0, true
			continue
		}
		if worked && r.Lists != nil {
			wake.poke()
		}
		worked = false
		if err == nil {
			failed = 0
		} else if failed < retryTries {
			wait = min(retryFirst<<failed, retryLast)
			failed++
		}
		var due <-chan time.Time
		stop := func() bool { return false }
		if wait > 0 {
			due, stop = r.armSeasons(wait)
		}
		select {
		case <-ctx.Done():
		case <-woken:
			failed = 0
		case <-over:
		case <-fed:
		case <-due:
		}
		stop()
	}
}

func (r Runner) armSeasons(wait time.Duration) (<-chan time.Time, func() bool) {
	if r.seams != nil && r.seams.armSeasons != nil {
		return r.seams.armSeasons(wait)
	}
	t := time.NewTimer(wait)
	return t.C, t.Stop
}

// leadSeasons starts the loop for a term, if there is one, and returns how to end
// it: it is over then.
func (r Runner) leadSeasons(ctx context.Context, store *keep.Store, wake, ended *signal, walks *keep.Walks) (stop func()) {
	if r.Seasons == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var loop sync.WaitGroup
	loop.Go(func() { r.seasonLoop(ctx, store, wake, ended, walks) })
	return func() {
		cancel()
		loop.Wait()
	}
}

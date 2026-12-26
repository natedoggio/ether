package match

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// earlyDays is how long before its known home release date a film's home
// release from a feed is believed.
const earlyDays = 14

// HomeRules is what SearchFrom takes into account besides a film's dates.
type HomeRules struct {
	Mode       string // the availability mode for films (config.Availability.ModeFor)
	OffsetDays int    // the owner's, on a known home release date
	Seen       bool   // a source has listed a home release (availability.Service.HomeReleaseSeen)
	Pinned     bool   // a strict pin chooses the release: there is nothing to search for
}

// Film says how far a film is from its home release.
type Film struct {
	Out    bool // in cinemas or later
	Home   bool // out at home, by its dates
	Search bool // Keep looks for it by itself
	// From is when it does if not now, zero if no date is known; Date is the
	// known home release date. Without a Date, From is where Ether stops
	// waiting for one.
	From, Date time.Time
	// early is since when a home release that a feed brings is believed though none
	// should exist yet: from earlyDays before the digital or disc date, once that is
	// so near. Zero: only the date counts.
	early time.Time
}

// SearchFrom is the one rule for when Keep looks for a film by itself: once it
// is out at home (homeDate), as the catalogue's digital mode judges a date, or a source has
// listed it so and the ranking takes a home release of it (homeTaken). One without
// any date waits for one. One more than a year after its cinema date is searched:
// the only home date known can be a new edition's. Anything but a film goes by
// its air date.
func SearchFrom(t *core.Title, r HomeRules, now time.Time) Film {
	if t.IsFutureRelease(now) {
		return Film{From: t.Released}
	}
	f := Film{Out: true, Home: true, Search: true}
	if t.Type != core.TypeMovie || t.ManualType != "" || t.Key.Kind() == core.KindLocal {
		return f
	}
	home := homeDate(t)
	from, dated := catalog.MovieHomeReleaseFrom(t, home, r.OffsetDays)
	f.Home = catalog.MovieHomeReleaseAdmitted(t, home, now, 0)
	f.Out = f.Home || !t.Released.IsZero()
	// A film on television is no copy to be had.
	if early := t.HomeVideoReleased.AddDate(0, 0, -earlyDays); t.HomeReleaseChecked && !t.HomeVideoReleased.IsZero() && !now.Before(early) {
		f.early = early
	}
	if longAfterCinema(t, now) {
		return f
	}
	if catalog.MovieHomeReleaseAdmitted(t, home, now, r.OffsetDays) {
		return f
	}
	f.Search = r.Pinned || r.Seen && homeTaken(t, now) || f.Out && r.Mode == config.ModeImmediate
	if f.From = from; dated {
		f.Date = home
	}
	return f
}

// longAfterCinema is whether at is more than a year after the cinema date of film t: a
// home date as late as that can be a new edition's.
func longAfterCinema(t *core.Title, at time.Time) bool {
	return !t.Released.IsZero() && t.Released.Before(at.AddDate(-1, 0, 0))
}

// HomeDay is the home release date that film t is waited for, zero if none is known or
// none counts any more: then it goes by its cinema date.
func HomeDay(t *core.Title) time.Time {
	if home := homeDate(t); !longAfterCinema(t, home) {
		return home
	}
	return time.Time{}
}

// homeDate is when film t is or was out at home, zero if that is not known: its
// digital or disc date, and the one on television only where it has no such date.
func homeDate(t *core.Title) time.Time {
	switch {
	case !t.HomeReleaseChecked:
		return time.Time{}
	case !t.HomeVideoReleased.IsZero():
		return t.HomeVideoReleased
	}
	return t.HomeReleased
}

// homeTaken reports whether the ranking takes a home release of film t posted now,
// or refuses it as a fake: then a search for it would find nothing to add.
func homeTaken(t *core.Title, now time.Time) bool {
	posted := core.Release{Info: core.ReleaseInfo{Source: core.SourceWEBDL}, PubDate: now}
	return releasepolicy.MoviePublicationFor(t, now).Reject(posted) == ""
}

// Fed says what Keep takes of the feeds for t now, nil for nothing; the leader and
// the job ask it alike. A film's row has to say whose it is, by the year in its name
// or by an ID that its source gives: a name alone can be an older film's. Before the
// home release no word in the name may say that it is from a cinema. Once there is a
// search for the film that is all, for the rest is up to the ranking. Before that it
// has to be a home release that says when it was posted: from earlyDays before a
// known digital or disc date, or without one, for then it is itself what a source has
// listed, and the ranking still refuses it in its first weeks in cinemas. A search
// still waits. since is for core.WithHomeSince (Film.early).
func (f Film) Fed(t *core.Title) (since time.Time, takes func(core.Release) bool) {
	if t.Type != core.TypeMovie {
		if !f.Search {
			return since, nil
		}
		return since, func(core.Release) bool { return true }
	}
	if !f.Search && f.early.IsZero() && !(f.Out && t.HomeVideoReleased.IsZero()) {
		return since, nil
	}
	return f.early, func(r core.Release) bool {
		switch {
		case !names(t, r), f.tooEarly(t, r):
			return false
		case f.Search:
			return true
		}
		return releasepolicy.IsHomeVideoSource(releaseparse.Parse(r.Name).Source) && !r.PubDate.IsZero() && !r.PubDate.Before(f.early)
	}
}

// names reports whether r says that it is film t, and not one that is called alike.
func names(t *core.Title, r core.Release) bool {
	ids := r.ReportedTitleIDs()
	if r.Target != nil && ids == (core.IDs{}) {
		ids = r.Target.ReportedIDs
	}
	same, _ := releaseparse.CompareTitleIDs(ids, t.IDs)
	year := releaseparse.Parse(r.Name).Year
	return same || year != 0 && t.Year != 0 && releaseparse.YearMatches(year, t.Year)
}

// fromCinema reports whether r, a release or a file of one, is from before the home
// release of film t by any word of its name.
func fromCinema(t *core.Title, r core.Release) bool {
	return r.Info.Source == core.SourceCam || r.Info.Source == core.SourceScreener ||
		releaseparse.NamesCinema(r.Name, append([]string{t.Title, t.OriginalTitle, t.EnglishTitle}, t.AlternativeTitles...)...)
}

// tooEarly reports a release from a cinema while the film t has no home release yet,
// whoever found it, a search or a feed.
func (f Film) tooEarly(t *core.Title, r core.Release) bool { return !f.Home && fromCinema(t, r) }

// asks is the one rule for whether the sources are to be asked for the job j, which has no release
// of its own: the step of j and the round of another version (reviewVersion) go by it alike. A
// person asked for this look and no source has answered it yet, whatever the dates of the film
// are; else Ether searches for the film by itself by now, which an upgrade never is.
func (f Film) asks(j keep.Job) bool {
	_, answered := j.Answer()
	if pressed := j.Kind == keep.JobRetry || j.Kind == keep.JobUpgrade && !j.Automatic(); pressed && !answered {
		return true
	}
	return f.Search && j.Kind != keep.JobUpgrade
}

type searcher = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error)

// takes is search for what Keep takes of the feeds for the film (Fed).
func (f Film) takes(search searcher) searcher {
	return func(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
		since, takes := f.Fed(t)
		if takes == nil {
			return nil, nil // its date is another now
		}
		rows, err := search(core.WithHomeSince(ctx, since), t, as)
		return slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool { return !takes(r) }), err
	}
}

// home is search without what is from a cinema, while the film t has no home release yet.
func (f Film) home(search searcher) searcher {
	return func(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
		rows, err := search(ctx, t, as)
		return slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool { return f.tooEarly(t, r) }), err
	}
}

// look is how one step looks for its title.
type look struct {
	film Film
	// waits: the film is not searched for yet, and nobody asked for this look.
	// search asks no indexer then.
	waits  bool
	search searcher
	found  []keep.Pick // by the search a person asked for (keep.Job.Answer)
	// fed: the job tries what the feeds brought alone, or a season's NZBs (keep.Job.Tries),
	// and asks no indexer as long as it does. told: an upgrade goes on with what its search found.
	fed, told bool
}

// look decides that. A pick and a season's job have their own release, and a
// Search, Try again or cleared pick is a person's until a source has answered
// it; a Keep press asks for no search. While an add is open nobody searches for
// a film that waits. With an error only waits is to be relied on.
func (p *pass) look(ctx context.Context, j keep.Job, t *core.Title, exact, sending bool, now time.Time) (look, error) {
	l := look{film: Film{Out: true, Home: true, Search: true}, search: p.search}
	p.film = l.film
	tries, ok := j.Tries()
	if l.fed = ok && !exact; l.fed {
		l.search = p.again(tries)
	}
	if p.Home == nil || t.Type != core.TypeMovie {
		if p.up != nil {
			l = p.lookBetter(j, l)
		}
		return l, nil
	}
	rules, err := p.Home(ctx, t)
	l.film = SearchFrom(t, rules, now)
	p.film = l.film
	if p.up != nil {
		return p.lookBetter(j, l), err
	}
	if l.fed {
		l.search = l.film.takes(l.search)
		return l, err
	}
	if exact || l.film.Home && l.film.Search {
		return l, nil
	}
	found, answered := j.Answer()
	if l.waits = !l.film.asks(j) || !l.film.Search && sending; !l.waits && j.Kind == keep.JobRetry && !answered {
		l.search = p.asked(j)
		return l, nil
	}
	if l.waits {
		l.found, l.search = found, p.Stored
	}
	if search := l.search; search != nil && !l.film.Home && !rules.Pinned {
		l.search = l.film.home(search)
	} else if search == nil {
		l.search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return nil, nil }
	}
	return l, err
}

// asked is the search a person asked for. What it finds is written down before
// anything is done with it. An upgrade writes down what is better than its copy, and
// goes on with that. With a look more to come (gaps.go) nothing is written down.
func (p *pass) asked(j keep.Job) searcher {
	return func(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
		outside := ctx
		ctx, answers := core.WithSourceAnswers(ctx)
		out, err := p.review(ctx, t, as)
		core.NoteSourceAnswers(outside, answers)
		v := out.Verdict(err)
		if p.up != nil {
			var berr error
			if out.Eligible, berr = p.betterOnes(t, out.Eligible); berr != nil {
				return nil, berr
			}
		}
		if v != core.KeepReviewComplete && v != core.KeepReviewPartial {
			return out.Eligible, err
		}
		var later func(core.Release) (core.Release, bool)
		if p.nzbs() {
			later = p.Usenet.Later
		}
		found := keep.FoundPicks(out.Eligible, later)
		if len(found) == 0 && looksMore(j, err, p.now) && !gapFor(p.list, gapOf(err)).Until.IsZero() || holdsOff(j, err, p.now) {
			return out.Eligible, err
		}
		if missed(err) {
			err = core.ErrSourceUnavailable // the job goes by the answer now, and asks nobody again
		}
		if nerr := p.Store.NoteAnswer(ctx, j, found, p.nobody && answers.SparedFor(nil)); nerr != nil {
			return nil, nerr
		}
		return out.Eligible, err
	}
}

// again ranks what an earlier search found, without asking a source.
func (p *pass) again(found []keep.Pick) searcher {
	return func(ctx context.Context, t *core.Title, as core.KeepAsker) (out []core.Release, _ error) {
		if p.Offered == nil {
			return nil, nil
		}
		for _, f := range found {
			r := offered(f)
			rows, err := p.Offered(ctx, t, as, r.release())
			if err != nil {
				return nil, err
			}
			out = append(out, r.itself(rows)...)
		}
		return out, nil
	}
}

// follow is a film's job, or one with an offer of the feeds, that has an open add,
// its own or another's: the reconciler
// reads what becomes of that.
func (p *pass) follow(ctx context.Context, j keep.Job) runner.Result {
	return p.gone(ctx, j, decision{result: runner.Result{Verdict: runner.Retry, Coverage: j.Coverage}})
}

// wait is a look that asks no indexer: it goes on with what the search of a
// person found, then takes a copy that Ether's library knows and an account has.
// Without either, r is what becomes of the job: it follows an add or a download,
// or waits for the film.
func (p *pass) wait(ctx, step, long context.Context, j keep.Job, t *core.Title, as core.KeepAsker, prior Resume, l look, now time.Time) (d decision, r runner.Result, found bool) {
	try := func(search searcher, prior Resume) (over bool) {
		d = p.match(ctx, search, t, as, prior, false, now)
		d.result.Search = nil // nobody was asked
		switch {
		case ctx.Err() != nil:
			r = runner.Result{Err: ctx.Err()}
		case !current(p.accounts):
			r = runner.Result{Verdict: runner.AccountUnreadable}
		case len(d.routes) > 0:
			found = true
		case d.result.Err == nil && (d.result.Verdict == runner.AwaitingAdd || d.result.Verdict == runner.Unverified):
			return false
		default:
			r = d.result
		}
		return true
	}
	if len(l.found) > 0 {
		if try(p.again(l.found), Resume{}) {
			return d, r, found
		}
		if p.Add != nil && len(d.candidates) > 0 {
			r = p.execute(step, long, j, t, as.Profile, d, now)
			if p.took != nil {
				return *p.took, r, true
			}
			if r.Settle != nil || r.Err != nil || r.Verdict != runner.NoRelease && r.Verdict != runner.Exhausted {
				return d, r, false
			}
		}
	}
	if try(l.search, prior) {
		return d, r, found
	}
	return d, runner.Result{Verdict: runner.Unreleased, ReleaseDate: l.film.From, ResumeRelease: keep.OnlyWaits(d.result.ResumeRelease)}, false
}

package match

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A search for a title that is kept in several versions is a round (runner.Round). The version
// whose turn it is asks the sources of all that miss a copy, or that a person has a better one
// looked for, those that wait for an account too, and the jobs of the others have their turn right after its own. Each goes by what the sources
// said, by its own rules, sources and waits, as if it had asked, and has nobody to ask (Join):
// what it misses then, it asks for in a turn of its own. A turn of its own can find that the last
// round answers for it still, and asks nobody either. That is the resolver's to say
// (Service.ReviewVersionForKeep), which keeps the answer, so a pass that is made anew meanwhile
// loses nothing. Nothing is written down for another version.

// sameRound is how soon the next search of a version is one with that of another.
const sameRound = time.Hour

// mayAsk is the one place that a step asks before it has the sources searched for t alone, and the
// only one that holds it back before its time (runner.Vain). That is the round it makes then
// (reviewVersion has that of several versions). What is answered without the sources is none: by a
// strict pin, or by the round of another version. ctx is that of the search, which says for whom
// it is now (paid).
func (p *pass) mayAsk(ctx context.Context, t *core.Title) (context.Context, error) {
	switch {
	case p.joins, p.Pinned != nil && p.Pinned(t.Key):
	case p.until.After(p.now):
		p.over = true
		return ctx, core.ErrKeepRoundOver
	default:
		p.round = &runner.Round{}
	}
	return p.paid(ctx)
}

// paid is ctx for a search that leaves now, on the part of a source's day that is for whoever the
// job is for by now. If that is nobody, for the title is let go, is wanted otherwise or was
// pressed for since the step began, nothing is asked: what it brought would be dropped (keep.Store.Advance).
func (p *pass) paid(ctx context.Context) (context.Context, error) {
	if p.joins || p.job.ID == 0 {
		return ctx, nil // it asks nobody, or is no job
	}
	stands, nobody, err := p.Store.Stands(ctx, p.job)
	if err != nil {
		return ctx, err
	}
	if p.over = !stands; p.over {
		return ctx, core.ErrKeepRoundOver
	}
	if p.nobody = nobody; nobody {
		return core.WithListSearch(ctx), nil
	}
	return core.PaidByPerson(ctx), nil
}

// shares reports whether the job searches together with those of the title's other versions: for
// its copy, or for a better one because a person asked.
func (p *pass) shares() bool { return p.seesOthers() && p.Version != nil }

// seesOthers reports whether the job goes by what another version of its title has or gets as by
// any release that it finds: one that may end with that (undecided), and an upgrade, which weighs
// it against its copy.
func (p *pass) seesOthers() bool { return p.several && (!p.decided || p.up != nil) }

// review is the search of a step, with what became of all that was found.
func (p *pass) review(ctx context.Context, t *core.Title, as core.KeepAsker) (out core.KeepReview, err error) {
	if p.shares() {
		return p.reviewVersion(ctx, t, as)
	}
	if p.Review == nil {
		out.Eligible, err = p.search(ctx, t, as)
		return out, err
	}
	if ctx, err = p.mayAsk(ctx, t); err != nil {
		return out, err
	}
	out, err = p.Review(ctx, t, as)
	p.over = p.over || errors.Is(err, core.ErrKeepRoundOver)
	return out, err
}

// search is review for whoever wants the releases alone.
func (p *pass) search(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
	if p.shares() {
		out, err := p.reviewVersion(ctx, t, as)
		return out.Eligible, err
	}
	ctx, err := p.mayAsk(ctx, t)
	if err != nil {
		return nil, err
	}
	out, err := p.Search(ctx, t, as)
	p.over = p.over || errors.Is(err, core.ErrKeepRoundOver)
	return out, err
}

// reviewVersion is the search for a version among several. Whether the sources are asked now,
// for all that are to be searched for, or an answer is held is said with it.
func (p *pass) reviewVersion(ctx context.Context, t *core.Title, as core.KeepAsker) (core.KeepReview, error) {
	ctx, err := p.paid(ctx)
	if err != nil {
		return core.KeepReview{}, err
	}
	q := core.KeepRound{KeepAsker: as, Now: p.now, Since: p.job.PressedAt(p.nobody), Held: p.until.After(p.now)}
	var jobs []keep.VersionJob
	if !p.joins {
		if jobs, err = p.Store.Searching(ctx, p.job); err != nil {
			return core.KeepReview{}, err
		}
		// One that waits for the film has no use for the answer.
		jobs = slices.DeleteFunc(jobs, func(o keep.VersionJob) bool { return !p.film.asks(o.Job) })
	}
	for _, o := range jobs {
		v := core.KeepVersion{KeepAsker: o.As, List: o.Behind, Since: o.PressedAt(o.Behind)}
		if o.WaitsForAccount() || o.Due(p.now.Add(sameRound)) {
			q.Due = append(q.Due, v)
		} else {
			q.Beside = append(q.Beside, v)
		}
	}
	out, err := p.Version(ctx, t, q)
	if p.over = errors.Is(err, core.ErrKeepRoundOver); p.over {
		return out.KeepReview, err
	}
	if len(out.Steps) == len(out.Eligible) {
		p.steps = map[string]int{}
		for i, r := range out.Eligible {
			p.steps[sameRelease(r)] = out.Steps[i]
		}
	}
	if out.Asked {
		p.round = &runner.Round{Read: out.Read}
		for _, o := range jobs {
			if slices.Contains(out.Serves, o.As) {
				p.round.Versions = append(p.round.Versions, o.Job)
			}
		}
	}
	return out.KeepReview, err
}

// answeredBy is s for a turn in that round: whatever is searched for is read of its answer.
func (s Sources) answeredBy(of *runner.Round) Sources {
	s.Review = of.Read
	s.Version = func(ctx context.Context, t *core.Title, q core.KeepRound) (core.KeepAnswer, error) {
		out, err := of.Read(ctx, t, q.KeepAsker)
		return core.KeepAnswer{KeepReview: out}, err
	}
	s.Search = func(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
		out, err := of.Read(ctx, t, as)
		return out.Eligible, err
	}
	s.SearchSeason = func(ctx context.Context, t *core.Title, as core.KeepAsker, _ string) ([]core.Release, error) {
		return s.Search(ctx, t, as)
	}
	return s
}

// unsearched is what becomes of a step that would have searched for j, but has no answer. If the
// title is left alone for a while it looks again after that. If the answer of the round is gone,
// for the settings were saved meanwhile for example, it waits as before, and has a turn of its
// own in a minute if that is over sooner.
func (p *pass) unsearched(j keep.Job) runner.Result {
	if !p.joins {
		return runner.LooksAt(j, p.until)
	}
	r := runner.Result{Verdict: runner.Retry, Rests: true, WaitSkip: j.WaitSkip, WaitEnds: j.WaitUntil}
	if j.WaitsForAccount() {
		r.WaitProviderID, r.WaitAccountFP, r.WaitNeed = j.WaitProviderID, j.WaitAccountFP, j.WaitNeed
	}
	at := p.now.Add(time.Minute)
	for _, own := range []time.Time{j.RetryAt, j.WaitUntil} {
		if own.After(at) {
			at = own
		}
	}
	r.Err = &core.SourceCooldownError{Until: at, Cause: core.ErrKeepRoundOver}
	return r
}

// undecided is the one rule for whether the job may end with what another version of its title
// has: the title is kept in several, no add of this version's own is open, and it is no pick, no
// upload and nothing else that names its release (a copy that is put back, a season's job, an
// upgrade). An add that an account refused is no choice any more.
func (p *pass) undecided() bool { return p.several && !p.decided }

// waitedInVain reports whether j has searched and found nothing to try, or an account that takes
// it: it goes by what is there for it first (spare).
func (p *pass) waitedInVain(j keep.Job) bool {
	return p.undecided() && p.up == nil && (j.WaitsForAccount() || j.Outcome == keep.JobNoRelease || j.Outcome == keep.JobExhausted || j.Outcome == keep.JobUnreleased)
}

// spare is for a version that would wait for an account now: the copy that another version of t
// has, or for an episode a pack of its show, if this one would take it by its own profile, pin
// and blocks. Nobody is asked for it, and whatever cannot be told is none.
func (p *pass) spare(ctx context.Context, t *core.Title, now time.Time) (decision, bool) {
	if !p.undecided() || p.RankHeld == nil || !p.until.After(now) && p.over && !p.job.WaitsForAccount() || !p.loaded && p.load(ctx, now) != nil {
		return decision{}, false
	}
	its, err := p.Store.HeldBeside(ctx, t.Key, keep.StoryOf(t), p.slot)
	if err != nil {
		return decision{}, false
	}
	var held []core.Release
	for _, h := range its {
		if r, err := p.recorded(ctx, h.Hold); err == nil {
			held = append(held, r)
		}
	}
	if show := t.EpisodeShowKey(); show != 0 && p.Episodes != nil {
		packs, err := p.heldBy(ctx, show)
		if err != nil {
			return decision{}, false
		}
		of, err := p.Store.OthersHave(ctx, p.slot, hashes(packs))
		if err != nil {
			return decision{}, false
		}
		held = append(held, slices.DeleteFunc(packs, func(r core.Release) bool { return !of[r.TorrentInfoHash()] })...)
	}
	return p.bestHeld(ctx, t, p.as, held, its, now)
}

// waitsOrAnew is the end of a step that can wait for another version's add (keep.Job.OthersUntil),
// or that goes by what the job was lent for such a wait. The job waits for one also if it was
// met on the account that loads it. With the first look it is lent what its search found, so
// that nobody is asked while that is on its way: by an open add, or without one because the
// account still loads it, as each step sees anew. If it comes to nothing the job searches again
// at once.
func (p *pass) waitsOrAnew(ctx context.Context, j keep.Job, lent bool, r runner.Result) runner.Result {
	if r.Verdict == runner.Downloading && r.Err == nil && p.several && !r.Others && len(p.pending) > 0 {
		open, err := p.Store.OpenAdds(ctx, hashes(p.pending))
		if err != nil {
			r.Err = err
			return r
		}
		r.Others = len(open) > 0
	}
	_, fed := j.Fed()
	switch {
	case lent && r.Settle == nil && r.Publish == nil && r.NoRoom.IsZero() && (r.Verdict == runner.NoRelease || r.Verdict == runner.Exhausted && j.TriesLeft(0)):
		r.Verdict, r.Err, r.Found, r.Anew = runner.Refused, nil, "", true
	case lent || fed || p.up != nil:
	case r.Others || r.Verdict == runner.Downloading && r.Err == nil && len(p.pending) > 0 && j.OthersUntil.After(p.now):
		var on []string
		for _, a := range r.Attempts {
			if a.Outcome == "pending" {
				on = append(on, a.Content)
			}
		}
		p.lend(ctx, &r, on)
	case p.lastTry(j, r) && slices.ContainsFunc(p.rows, func(rel core.Release) bool {
		return isUnproven(keep.NoteAttempts(j, r.Attempts, p.now).Attempts, rel)
	}):
		// That was its last try, and it asks nobody after it. An NZB that is saved and that nobody
		// could prove costs none: with what it has found it can still take that.
		p.lend(ctx, &r, nil)
	}
	return r
}

// lastTry reports whether the step that ended with r took the last try of the job: with the add
// that it sent, or with an NZB that it found to be of no use, whichever step downloaded that.
func (p *pass) lastTry(j keep.Job, r runner.Result) bool {
	open := 0
	if r.Settle != nil {
		open = 1 // it is not counted yet
	}
	after := keep.NoteAttempts(j, r.Attempts, p.now)
	return after.TriesUsed()+open > j.TriesUsed() && !after.TriesLeft(open)
}

// isUnproven reports whether rel is an NZB that these notes say nobody could prove.
func isUnproven(notes []keep.Attempt, rel core.Release) bool {
	return rel.Protocol == core.ProtocolUsenet && keep.Unproven(notes, rel.ID)
}

// lend has the job go by what this step found, for as long as one of the torrents on is on its
// way. With no try left it goes by that to its end. An NZB that nobody could prove is saved: it
// is written down by its place in the store, for the address at its indexer may be one that must
// not be written down.
func (p *pass) lend(ctx context.Context, r *runner.Result, on []string) {
	notes := keep.NoteAttempts(p.job, r.Attempts, p.now).Attempts
	var later func(core.Release) (core.Release, bool)
	if p.nzbs() {
		later = func(rel core.Release) (core.Release, bool) {
			if isUnproven(notes, rel) {
				if key, _, err := p.savedNZB(ctx, rel); err == nil && key != "" {
					rel.GUID, rel.NZBURL, rel.ContentID = "", "", string(key)
					return rel, true
				}
			}
			return p.Usenet.Later(rel)
		}
	}
	r.Lent, r.Spared = keep.FoundPicks(p.rows, later), p.spared
	for i, rel := range p.rows { // what it waits for or can still take is one of them, however many are before it
		hash := rel.TorrentInfoHash()
		wanted, is := slices.Contains(on, hash), func(f keep.Pick) bool { return f.Content == hash }
		if isUnproven(notes, rel) {
			wanted, is = true, func(f keep.Pick) bool { return f.Release == rel.ID }
		}
		if wanted && !slices.ContainsFunc(r.Lent, is) {
			r.Lent = append(r.Lent, keep.FoundPicks(p.rows[i:i+1], later)...)
		}
	}
}

// addsClosed reports whether no add of a torrent is open that j was lent.
func (p *pass) addsClosed(ctx context.Context, j keep.Job) (bool, error) {
	var of []string
	found, _ := j.Answer()
	for _, f := range found {
		if f.Content != "" {
			of = append(of, f.Content)
		}
	}
	open, err := p.Store.OpenAdds(ctx, of)
	return len(open) == 0, err
}

// sameRelease names what one source calls the same, or the torrent.
func sameRelease(r core.Release) string { return cmp.Or(r.TorrentInfoHash(), r.IndexerID+" "+r.ID) }

// sameQuality tells whether two releases are of one quality, nil if nobody asks: only
// NZBs and what another version has are chosen by that. Of a search for a version it is what
// that said (core.KeepReview.Steps).
func (p *pass) sameQuality() func(string, core.Release, core.Release) bool {
	if p.steps != nil {
		return func(_ string, a, b core.Release) bool {
			x, known := p.steps[sameRelease(a)]
			y, ok := p.steps[sameRelease(b)]
			return known && ok && x == y
		}
	}
	if p.Usenet != nil {
		return p.Usenet.SameQuality
	}
	return nil
}

// take ends the walk of a step with d, the copy in a torrent that another version or, for an
// upgrade, an account has.
func (p *pass) take(d decision, rel core.Release, r runner.Result) runner.Result {
	if r.Search != nil {
		r.Search.Why = keep.ChoseHeld
	}
	note(&r, keep.Attempt{ReleaseID: rel.ID, Outcome: "matched", Content: rel.InfoHash})
	r.Verdict, r.Err, r.Found, r.FoundContent = runner.Matched, nil, "", ""
	d.result, d.uncached = r, true
	p.took = &d
	return r
}

// lastResort is for a version whose step ended with r. If it is to wait for an account now, as
// the step has just learned, it takes what is there for it (spare). An episode with nothing left
// to try takes the file that a torrent of another version has for it, though no search lists that
// for it. While none of its sources has answered, or its look for one that is missing is still to
// come, they can have something of its own.
func (p *pass) lastResort(ctx context.Context, j keep.Job, t *core.Title, searched, r runner.Result, now time.Time) bool {
	if !p.undecided() || r.Settle != nil {
		return false
	}
	if r.Verdict == runner.Retry && r.WaitAccountFP != "" {
		d, ok := p.spare(ctx, t, now)
		if ok {
			d.result.Search, d.result.Coverage = r.Search, r.Coverage
			if d.result.Search != nil {
				d.result.Search.Why = keep.ChoseHeld
			}
			p.took = &d
		}
		return ok
	}
	if r.Verdict != runner.NoRelease && r.Verdict != runner.Exhausted {
		return false
	}
	if searched.Nobody || looksMore(j, &core.KeepGapError{Until: searched.Source, Err: core.ErrSourceUnavailable}, now) {
		return false
	}
	d, ok := p.fromHeld(ctx, j, t, p.as, true, now)
	if ok {
		d.result.Search, d.result.Coverage = r.Search, r.Coverage
		p.took = &d
	}
	return ok
}

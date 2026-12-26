package match

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Usenet is how the matcher gets a copy from Usenet: the NZB saved, its file
// chosen and every article of it found. All of it runs behind whoever plays.
type Usenet struct {
	// Set is the fingerprint of the providers now, "" without any.
	Set func() string
	// Known reports whether every live server knows kept NZBs as this one does
	// (keep.NZBCheckStep); nil for yes. While one does not, no job takes one: that
	// server may get the job next.
	Known func(context.Context) (bool, error)
	// SeasonsKnown is Known for the NZBs of a season's job (keep.SeasonNZBStep).
	SeasonsKnown func(context.Context) (bool, error)
	// TitlesKnown is Known for NZBs of the feeds that a title's own job is offered (keep.TitleNZBStep).
	TitlesKnown func(context.Context) (bool, error)
	// Playing reports that a play on this server needs the Usenet providers.
	Playing func() bool
	// SameQuality reports whether the profile holds two releases for the same
	// quality.
	SameQuality func(profile string, a, b core.Release) bool
	// Names is the indexer of a release and its names there, as a receipt has
	// them; "" when Keep may not download it.
	Names func(core.Release) (indexer string, names []string)
	// Stored is the vault key of the release's NZB, "" when it has none.
	Stored func(context.Context, core.Release) (vault.Key, error)
	// StoredAll says of each of the releases whether it has one, in one question.
	StoredAll func(context.Context, []core.Release) ([]bool, error)
	// Later is a release with its GUID and link as they are written down (keep.Pick);
	// false if it could not be downloaded later.
	Later func(core.Release) (core.Release, bool)
	// Fetch downloads the NZB into the vault, under the receipt in its
	// context. End is what its error says; sent: the request left.
	Fetch func(context.Context, core.Release) (vault.Key, error)
	End   func(err error, sent bool) (core.KeepFetchEnd, time.Time)
	// Layout reads which files the posting has, the one that would play for
	// the release first. outcome is what it says of a posting without one
	// (keep.NZBNotMedia and the like), "" with an error that says nothing. With file
	// it is that one that comes first, or none. Once yield reports true it asks for
	// nothing more.
	Layout func(ctx context.Context, rec *vault.Record, r core.Release, file string, yield func() bool) (l *vault.Layout, outcome string, err error)
	// Check asks for every article of a file. An error that is
	// core.ErrNotMediaFile says that the file cannot be checked at all.
	Check func(context.Context, *vault.Record, vault.Member) (core.CopyResult, error)
	// Look is Check for a file that is kept already (CheckNZB), and Turn has one of
	// the two run at a time; nil for no order.
	Look func(context.Context, *vault.Record, NZBAsk) (NZBAnswer, error)
	Turn *NZBTurn
	// Serves reports whether any provider can be asked now: then what cannot be read is
	// the posting's fault. Nil for no.
	Serves func() bool
	// Find looks for videos of these sizes in the posting, also in its archives (stream.FindPosted).
	// An error says that Usenet did not tell.
	Find func(ctx context.Context, rec *vault.Record, sizes []int64) ([]NZBVideo, error)
}

// NZBVideo is a video of a posting: the file it is in, counted from 1, and what it is called in
// the archive In. The size is its real one.
type NZBVideo struct {
	Post       int
	Member, In string
	Name       string
	Size       int64
}

// nzbTime bounds the work on one NZB: a whole check of a very large file
// takes minutes. The job's lease is renewed meanwhile.
var nzbTime = 5 * time.Minute

const (
	// nzbAgain is the first wait after a round that said nothing of a
	// release. The next is twice as long, and after nzbRounds it is a day.
	nzbAgain = keep.NZBAgain
	// playAgain is the first wait while somebody plays from Usenet, and playLonger the
	// longest, for a play of hours (playWait).
	playAgain  = time.Minute
	playLonger = 10 * time.Minute
	// grabSettles is when a download that was cut short has certainly ended:
	// the indexer client gives one 90 s, and it may still save the NZB.
	grabSettles = 2 * time.Minute
	// nzbSpreads is how long a post can take until every server has all of it. An article
	// that is missing says nothing before that.
	nzbSpreads = keep.NZBSpreads
)

// nzbEnd is how the work on one NZB ended without a copy.
type nzbEnd struct {
	outcome string    // what became of it (keep.NZBRefused and the others)
	until   time.Time // without an outcome: when it may be tried again
	// undecided: this round said nothing of the release. nzbRounds of them
	// put it behind the others, or end it if it was never handed over.
	undecided bool
	indexer   bool  // its indexer gives out nothing to Keep until then
	share     bool  // for that is so for whom this is: nothing is said of the release then
	never     bool  // on any day
	saved     bool  // the NZB is there, and needs no indexer then
	all       bool  // the wait is for every NZB, and no round
	err       error // the step failed, and nothing is said
}

// nzbRounds is how often a release may leave open whether it can be had
// before all others go first.
const nzbRounds = 3

// knownFor is the question whether the servers that are up know the NZBs of such a job, by what the
// job gets, nil if nobody need be asked. What the feeds bring for a title is in the offer of one
// that waits (Fed), and in the answer of an upgrade that nobody pressed for (Automatic).
func (n *Usenet) knownFor(j keep.Job) func(context.Context) (bool, error) {
	_, fed := j.Fed()
	switch {
	case j.Kind == keep.JobSeason:
		return n.SeasonsKnown
	case fed, j.Automatic():
		return n.TitlesKnown
	}
	return n.Known
}

// nzbs reports whether Keep takes Usenet copies here now.
func (p *pass) nzbs() bool { return p.Usenet != nil && !p.older && p.Usenet.Set() != "" }

// tryNZB is the step's work on the NZB of rel, the one thing the step does. A
// release that cannot be used ends it as refused, and the job goes on at once
// with the next. long is the claim's context: the work may outlast a step. It
// goes on (true) only when no NZB can be tried now.
func (p *pass) tryNZB(long context.Context, j keep.Job, t *core.Title, rel core.Release, r runner.Result, w *walk, accept bool) (runner.Result, bool) {
	ctx, stop := context.WithTimeout(long, nzbTime)
	defer stop()
	picked := j.Reason == keep.ReasonPicked
	d, release, end := p.getNZB(ctx, j, t, rel, accept || picked)
	if len(d.routes) > 0 {
		if picked {
			d.binding.BoundBy, d.binding.ChosenAt = keep.BoundByPick, p.chosen()
		}
		note(&r, keep.Attempt{ReleaseID: rel.ID, Outcome: "matched"})
		r.Verdict, r.Err, r.Found, r.FoundContent = runner.Matched, nil, "", ""
		r.Release = release
		r.Publish = func(ctx context.Context, tx *keep.Store, j keep.Job) error {
			if p.Usenet.Set() != d.routes[0].AccountFP || p.mayTake(d.release) != "" {
				return keep.ErrStale // it was checked on other providers, or the title may not have it now
			}
			if err := p.stillBetter(d); err != nil {
				return err
			}
			return d.publish(ctx, tx, j)
		}
		return r, false
	}
	if end.err != nil && ctx.Err() != nil && long.Err() == nil {
		end = nzbEnd{undecided: true} // out of time: too slow now, and no verdict
	}
	if end.all {
		w.nzbs = end.until
		return r, true
	}
	if end.share && j.Kind != keep.JobSeason { // whose lead hears of it from its job
		// Nothing is noted, no time either: the next ordinary look asks anew.
		w.closed[rel.IndexerID] = closed{end.never}
		return r, true
	}
	r.Verdict, r.Err, r.Found, r.FoundContent = runner.Retry, end.err, rel.ID, ""
	if end.err != nil {
		return r, false
	}
	said := keep.Attempt{ReleaseID: rel.ID, Outcome: end.outcome}
	switch rounds := undecided(j, rel); {
	case end.outcome != "":
	case !end.undecided:
		said = keep.HeldNote(rel.ID, "", end.until)
		if said.Saved = end.saved; end.indexer {
			said.Indexer = rel.IndexerID
		}
	default:
		wait := min(nzbAgain<<min(rounds, 6), 24*time.Hour)
		if behind := keep.Unproven(j.Attempts, rel.ID); !picked && (behind || rounds+1 >= nzbRounds) {
			if !behind {
				had, err := p.handedOver(long, rel)
				if err != nil {
					r.Err = err
					return r, false
				}
				if !had {
					// It was only waited for. That ends the release, and takes no try.
					said.Outcome = keep.NZBRefused
					break
				}
			}
			// Behind the others, and from now on once a day at most.
			note(&r, keep.Attempt{ReleaseID: rel.ID, Outcome: keep.NZBUnproven})
			wait = 24 * time.Hour
		}
		until := p.now.Add(wait)
		if end.until.After(until) {
			until = end.until
		}
		said = keep.HeldNote(rel.ID, "", until)
		said.Account = keep.UsenetProvider
	}
	note(&r, said)
	if after := keep.NoteAttempts(j, r.Attempts, p.now).Attempts; len(after) == 0 || after[len(after)-1] != said {
		// The history has no room for it, and what it does not say would be
		// tried again.
		r.Verdict, r.Full = runner.Exhausted, true
		return r, false
	}
	if picked && said.Until != 0 {
		// A pick waits for its own release.
		r.Err = &core.SourceCooldownError{Until: time.UnixMilli(said.Until), Cause: core.ErrSourceUnavailable}
		return r, false
	}
	r.Verdict = runner.Refused
	if said.Outcome == keep.NZBUnproven {
		r.Found = "" // it is not refused, only put behind the others
	}
	return r, false
}

// storedNZBs are the NZBs among the candidates that are in the store.
func (p *pass) storedNZBs(ctx context.Context, candidates []core.Release) (map[int]bool, error) {
	if !p.nzbs() || p.Usenet.StoredAll == nil {
		return nil, nil
	}
	var rows []core.Release
	var at []int
	for i, rel := range candidates {
		if rel.Protocol == core.ProtocolUsenet {
			rows, at = append(rows, rel), append(at, i)
		}
	}
	if len(rows) == 0 {
		return nil, nil
	}
	has, err := p.Usenet.StoredAll(ctx, rows)
	if err != nil {
		return nil, err
	}
	stored := map[int]bool{}
	for n, i := range at {
		stored[i] = has[n]
	}
	return stored, nil
}

// handedOver reports whether the NZB of r was ever downloaded: its receipt says so, or the vault
// has it. The step's own time may be over.
func (p *pass) handedOver(ctx context.Context, r core.Release) (bool, error) {
	ctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	if indexer, names := p.Usenet.Names(r); indexer != "" {
		switch receipt, err := p.Store.LookupGrab(ctx, indexer, names); {
		case err != nil && !errors.Is(err, keep.ErrNotFound):
			return false, err
		case err == nil && slices.Contains([]keep.GrabOutcome{keep.GrabSaved, keep.GrabRejected, keep.GrabIncomplete}, receipt.Outcome):
			return true, nil
		}
	}
	key, err := p.Usenet.Stored(ctx, r)
	return key != "", err
}

// playWait is how long the job waits for a play to end: a fourth of what it has waited so
// far. Each look is a whole step, and during a film thousands of titles can wait for it.
func (p *pass) playWait() time.Duration {
	var waited time.Duration
	if since := p.job.WaitingSince; !since.IsZero() {
		waited = p.now.Sub(since)
	}
	return min(max(waited/4, playAgain), playLonger)
}

// undecided is how many rounds on rel said nothing of it.
func undecided(j keep.Job, rel core.Release) (rounds int) {
	for _, a := range j.Attempts {
		if a.ReleaseID == rel.ID && a.Account == keep.UsenetProvider {
			rounds++
		}
	}
	return rounds
}

// getNZB brings the NZB of r into the vault, unless it is there, and finds the
// title's file in it with every article. accept takes one that no check can
// prove (keep.NZBUnproven). With a copy, release drops the hold on the record.
func (p *pass) getNZB(ctx context.Context, j keep.Job, t *core.Title, r core.Release, accept bool) (d decision, release func(), end nzbEnd) {
	fail := func(err error) (decision, func(), nzbEnd) { return decision{}, nil, nzbEnd{err: err} }
	ended := func(outcome string) (decision, func(), nzbEnd) {
		return decision{}, nil, nzbEnd{outcome: outcome}
	}
	// wait: nothing is known of the release, unless somebody plays, when
	// nothing was asked of it.
	wait := func(err error) (decision, func(), nzbEnd) {
		if p.Usenet.Playing() || errors.Is(err, core.ErrPlaybackFirst) {
			return decision{}, nil, nzbEnd{until: p.now.Add(p.playWait()), all: true}
		}
		return decision{}, nil, nzbEnd{undecided: true}
	}
	// missing: the providers were asked for an article, and none has it. Until end one can
	// still get it: it is asked for once more then, and the title goes on with others. What the
	// NZB leaves out never comes.
	missing := func(end time.Time) (decision, func(), nzbEnd) {
		if !p.now.Before(end) {
			return ended(keep.NZBIncomplete)
		}
		return decision{}, nil, nzbEnd{until: end, saved: true}
	}
	u := p.Usenet
	if p.refuses(t, r) {
		return ended("refused") // since the search; a download would be for nothing
	}
	if !p.mayCome(t, r) {
		return fail(keep.ErrStale) // the sources are others now, so it is searched for anew
	}
	// The download is one small request to the indexer. No play waits for that.
	key, end := p.findNZB(ctx, j, t, r)
	if key == "" {
		return decision{}, nil, end
	}
	if p.up != nil && p.up.knows(string(key)) {
		return ended(keep.AttemptUnfit) // only now is it known what it is
	}
	known := r
	if known.ContentID = string(key); p.refuses(t, known) {
		return ended("refused") // what a person blocked, under another name
	}
	if u.Playing() {
		return wait(nil) // the download is kept, and that is all for now
	}
	drop := vault.Hold(p.Vault, string(key))
	defer func() {
		if len(d.routes) == 0 {
			drop()
		}
	}()
	entry, err := p.Vault.Entry(ctx, key)
	if err == nil && entry.Health == vault.HealthDead {
		return ended(keep.NZBIncomplete)
	}
	var full, rec *vault.Record // full has the passwords
	var crc int64
	if err == nil {
		full, err = p.Vault.Get(ctx, key) // from another server, if it is there
	}
	if err == nil {
		rec, crc, err = vault.ReadRecordFrame(ctx, p.Vault, key)
	}
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return ended(keep.NZBUnclear) // it was there, and is not downloaded twice
	case errors.Is(err, vault.ErrPayloadMissing):
		return wait(err) // it is on a server that is away
	case err != nil:
		return fail(err)
	case rec.NZB == nil || vault.ContentKey(rec.NZB) != key:
		return ended(keep.NZBNotMedia) // a source's own document, not a posting
	}
	member, ok := chooseNZB(t, r, rec.Layout, p.picked)
	if !ok {
		// Never opened, or opened for another episode.
		l, outcome, err := u.Layout(ctx, full, r, "", u.Playing)
		switch {
		case ctx.Err() != nil:
			return fail(ctx.Err())
		case outcome == keep.NZBIncomplete && errors.Is(err, core.ErrArticleAbsent):
			return missing(p.spreads(j, r, full, entry.Added))
		case outcome != "":
			return ended(outcome)
		case err != nil:
			return wait(err)
		}
		if member, ok = chooseNZB(t, r, l, p.picked); !ok {
			return ended(keep.NZBWrongFile)
		}
		if err := p.Vault.SetLayout(ctx, key, *l); err != nil {
			return fail(err)
		}
		if rec, crc, err = vault.ReadRecordFrame(ctx, p.Vault, key); err != nil {
			return fail(err)
		}
		if member, ok = chooseNZB(t, r, rec.Layout, p.picked); !ok {
			return fail(keep.ErrStale) // it was written anew just now
		}
	}
	if !p.marked.Allows(string(key), member.Name) || p.anotherNZB(t, r, rec.Layout, member.Name) {
		return ended(keep.NZBWrongFile) // not the file the title was marked with, or named as another
	}
	if ok, err := p.better(t, r, debrid.File{Path: member.Name, Size: member.Size}); err != nil {
		return fail(err)
	} else if !ok {
		return ended(keep.AttemptUnfit)
	}
	lost, here, err := p.Store.LostNZB(ctx, key, member.Name, u.Set())
	if err != nil {
		return fail(err)
	} else if here {
		return ended(keep.NZBIncomplete)
	}
	over, err := u.Turn.choose(ctx)
	if err != nil {
		return fail(err)
	}
	got, err := u.Check(ctx, rec, member)
	over()
	switch {
	case ctx.Err() != nil:
		return fail(ctx.Err())
	case errors.Is(err, core.ErrNotMediaFile):
		return ended(keep.NZBNotMedia)
	case err != nil:
		return wait(err)
	case !got.Damaged && (got.Verdict == core.CopyMissing && got.Asked > 0 || errors.Is(got.Why, core.ErrCopyArticleUncertain)):
		return missing(p.spreads(j, r, rec, entry.Added))
	case got.Verdict == core.CopyMissing, neverTold(got.Why) == keep.NZBIncomplete:
		return ended(keep.NZBIncomplete)
	case got.Verdict == core.CopyOK:
	case got.Asked == 0 && !u.Playing() && !errors.Is(got.Why, core.ErrPlaybackFirst):
		return decision{}, nil, nzbEnd{until: p.now.Add(nzbAgain), all: true} // no provider answers
	case neverTold(got.Why) == "":
		return wait(got.Why) // a provider is locked, slow or full, or somebody plays
	case lost:
		return ended(keep.NZBIncomplete) // without a proof no title gets it
	case !accept:
		return ended(keep.NZBUnproven)
	}
	at, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return fail(err)
	}
	set := u.Set()
	if set == "" || got.Providers != set {
		return wait(nil) // the providers changed during the check
	}
	b := keep.Binding{FilePath: member.Name, FileSize: member.Size, BoundBy: keep.BoundByMatch, Story: keep.StoryOf(t), Unproven: got.Verdict != core.CopyOK}
	// The record that was checked, and no other: Publish compares it.
	if !b.Prove(rec, crc, key) {
		return ended(keep.NZBNotMedia)
	}
	d = decision{
		hold:    keep.Hold{ReleaseID: r.ID, Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key), Name: r.Name, Size: r.Size, VerifiedAt: at},
		binding: b,
		routes: []keep.Route{{ProviderID: keep.UsenetProvider,
			ItemID: keep.NZBItem(member.Name), AccountFP: set, Origin: keep.OriginServed, Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{member.Name}},
			CheckedAt: at, CheckAgain: keep.NextNZBLook(at, postedAt(rec, entry.Added), 0.9+0.2*rand.Float64())}},
	}
	if !b.Unproven {
		d.routes[0].SeenAt = at
	}
	if d.release = r; p.up != nil {
		d.binding.Better, d.binding.Beside = p.up.why, p.up.held.Revision
	}
	return d, drop, nzbEnd{}
}

// spreads is until when a server can still get articles of the post of r (nzbSpreads), whose
// NZB is rec and was stored at stored: by its files, or else by what its indexer and the feeds
// say (keep.Pick.Listed). Zero if nobody says.
func (p *pass) spreads(j keep.Job, r core.Release, rec *vault.Record, stored time.Time) time.Time {
	listed := keep.PostedBy(stored, r.UsenetDate, r.PubDate)
	picks, ok := j.Tries()
	if !ok {
		picks, _ = j.Answer() // of an upgrade
	}
	for _, o := range picks {
		if at := time.UnixMilli(o.Listed); o.Listed != 0 && o.Source == r.IndexerID && o.Release == r.ID && !at.After(stored) {
			listed = sooner(listed, at)
		}
	}
	at := postedAt(rec, stored)
	if at.IsZero() {
		at = listed
	}
	if at.IsZero() {
		return at
	}
	return at.Add(nzbSpreads)
}

// neverTold is what a copy is to a job that no check can tell about, for why: it would
// be the same tomorrow. "" for what passes, or says nothing of the copy.
func neverTold(why error) string {
	if errors.Is(why, core.ErrCopyProviderContradicts) {
		return keep.NZBUnproven // every other article was found
	}
	for _, never := range []error{core.ErrCopyArticleUncertain, core.ErrCopyPartUnlisted, core.ErrCopyArticleUnusable} {
		if errors.Is(why, never) {
			return keep.NZBIncomplete
		}
	}
	return ""
}

// chooseNZB is the file of the title among those l names.
func chooseNZB(t *core.Title, r core.Release, l *vault.Layout, picked bool) (vault.Member, bool) {
	if l == nil {
		return vault.Member{}, false
	}
	files := make([]debrid.File, len(l.Members))
	for i, m := range l.Members {
		files[i] = debrid.File{Path: m.Name, Size: m.Size}
	}
	f, err := debrid.KeepChooseNZB(files, r, t, picked)
	if err != nil {
		return vault.Member{}, false
	}
	i := slices.IndexFunc(l.Members, func(m vault.Member) bool { return m.Name == f.Path })
	return l.Members[i], true
}

// findNZB is the vault key of r's NZB, downloaded when neither its receipt nor
// the vault has it and the job has a try left; "" with how that ended.
func (p *pass) findNZB(ctx context.Context, j keep.Job, t *core.Title, r core.Release) (vault.Key, nzbEnd) {
	key, receipt, err := p.savedNZB(ctx, r)
	if err != nil {
		return "", nzbEnd{err: err}
	}
	if key != "" {
		if receipt.Outcome == keep.GrabUnclear { // it was cut short here, and arrived
			if err := p.Store.SettleGrab(ctx, receipt.ID, keep.GrabSaved, string(key)); err != nil && !errors.Is(err, keep.ErrStale) {
				return "", nzbEnd{err: err}
			}
		}
		return key, nzbEnd{}
	}
	switch indexer, _ := p.Usenet.Names(r); {
	case indexer == "":
		return "", nzbEnd{outcome: "refused"}
	case receipt.ID == "":
	case receipt.Outcome == keep.GrabUnclear && p.now.Before(receipt.SentAt.Add(grabSettles)):
		return "", nzbEnd{until: receipt.SentAt.Add(grabSettles)}
	case receipt.Outcome != keep.GrabWaits:
		return "", nzbEnd{outcome: receiptSays[receipt.Outcome]}
	case p.now.Before(receipt.SettledAt):
		return "", nzbEnd{until: receipt.SettledAt}
	}
	if p.up == nil && !j.TriesLeft(0) || r.NZBURL == "" && r.ContentID != "" {
		// It is not saved any more. A new download were a try, or nobody knows its address.
		return "", nzbEnd{outcome: keep.NZBUnclear}
	}
	return p.fetchNZB(ctx, j, t, r)
}

// savedNZB is the vault key of r's NZB, "" if it is not saved, and the receipt of its download,
// if there is one.
func (p *pass) savedNZB(ctx context.Context, r core.Release) (key vault.Key, receipt keep.GrabReceipt, err error) {
	if indexer, names := p.Usenet.Names(r); indexer != "" {
		if receipt, err = p.Store.KnownGrab(ctx, indexer, names); err != nil && !errors.Is(err, keep.ErrNotFound) {
			return "", receipt, err
		}
	}
	// What was downloaded is known by its content. The indexer may have given
	// the release other names since.
	for _, content := range []string{receipt.ContentKey, r.ContentID} {
		if content == "" {
			continue
		}
		if _, err := p.Vault.Entry(ctx, vault.Key(content)); err == nil {
			return vault.Key(content), receipt, nil
		} else if !errors.Is(err, vault.ErrNotFound) {
			return "", receipt, err
		}
	}
	key, err = p.Usenet.Stored(ctx, r)
	return key, receipt, err
}

// fetchNZB downloads the NZB of r once: its receipt is written with the charge
// right before the request leaves, and stays whatever became of it. Only an
// answer that asks to wait lets it leave again.
func (p *pass) fetchNZB(ctx context.Context, j keep.Job, t *core.Title, r core.Release) (vault.Key, nzbEnd) {
	g := p.Store.NewGrabFor(j, p.nobody)
	g.Known = p.Usenet.knownFor(j)
	g.May = func(context.Context, *keep.Store) error {
		if !p.mayCome(t, r) {
			return keep.ErrStale // the sources are others since it began to wait
		}
		return nil
	}
	key, err := p.Usenet.Fetch(core.WithKeepGrab(ctx, g), r)
	// What follows is about a download that was made: it is written even when
	// the job was stopped meanwhile.
	after, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	settle := func(outcome keep.GrabOutcome, key vault.Key) error {
		err := p.Store.SettleGrab(after, g.ID, outcome, string(key))
		if errors.Is(err, keep.ErrStale) {
			return nil // it came from the vault, or with somebody else's download
		}
		return err
	}
	if err == nil {
		p.tried = true
		if err = settle(keep.GrabSaved, key); err != nil {
			return "", nzbEnd{err: err}
		}
		return key, nzbEnd{}
	}
	switch {
	case errors.Is(err, keep.ErrStale), errors.Is(err, keep.ErrNotLeader):
		return "", nzbEnd{err: err} // nobody wants it any more, or not from here
	case errors.Is(err, keep.ErrOlderServer):
		return "", nzbEnd{err: core.ErrSourceUnavailable} // it came since the step began: the job waits
	case errors.Is(err, core.ErrKeepGrabbed):
		return "", nzbEnd{until: p.now.Add(grabSettles)} // its receipt says how it ended
	}
	sent, lookup := g.Sent(after)
	if lookup != nil {
		return "", nzbEnd{err: lookup}
	}
	p.tried = p.tried || sent
	end, until := p.Usenet.End(err, sent)
	// An indexer that names a time is waited for until then. If that is near, or it names none,
	// it is a round like any other, or one that says so each time would be asked without end.
	never := false
	undecided := end == core.KeepFetchLater && !until.After(p.now.Add(nzbAgain))
	if !until.After(p.now) {
		until = p.now.Add(nzbAgain)
	}
	spent := func(grab keep.GrabOutcome, outcome string) (vault.Key, nzbEnd) {
		if err := settle(grab, ""); err != nil {
			return "", nzbEnd{err: err}
		}
		return "", nzbEnd{outcome: outcome}
	}
	switch end {
	case core.KeepFetchRefused:
		return spent(keep.GrabRefused, keep.NZBRefused)
	case core.KeepFetchUnusable:
		return spent(keep.GrabRejected, keep.NZBNotMedia)
	case core.KeepFetchIncomplete:
		return spent(keep.GrabIncomplete, keep.NZBIncomplete)
	case core.KeepFetchNever:
		var none *core.KeepPolicyError
		if never = errors.As(err, &none) && j.Reason != keep.ReasonPicked; !never {
			return "", nzbEnd{outcome: "refused"} // as an account that may not take a torrent
		}
		// It has none for whom this is. Somebody else can have some.
	}
	switch end {
	case core.KeepFetchOnceMore:
		more, err := g.Wait(after, until)
		if err != nil {
			return "", nzbEnd{err: err}
		} else if !more {
			return "", nzbEnd{outcome: keep.NZBRefused}
		}
		return "", nzbEnd{until: until}
	case core.KeepFetchDay, core.KeepFetchLater, core.KeepFetchNever:
		if err := g.Forget(after); err != nil {
			return "", nzbEnd{err: err}
		}
		return "", nzbEnd{until: until, undecided: undecided, indexer: !undecided, share: end != core.KeepFetchLater, never: never}
	}
	if ctx.Err() != nil {
		return "", nzbEnd{err: ctx.Err()} // the receipt stays, and says it for good
	}
	return "", nzbEnd{outcome: keep.NZBUnclear}
}

// receiptSays is what an earlier download of the same NZB tells a title whose
// NZB is not in the vault.
var receiptSays = map[keep.GrabOutcome]string{
	keep.GrabUnclear: keep.NZBUnclear, keep.GrabSaved: keep.NZBUnclear,
	keep.GrabRefused: keep.NZBRefused, keep.GrabRejected: keep.NZBNotMedia, keep.GrabIncomplete: keep.NZBIncomplete,
}
